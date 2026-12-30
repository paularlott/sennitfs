package mlog

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

var (
	simRuns = flag.Int("sim.runs", 300, "simulated runs")
	simFrom = flag.Uint64("sim.from", 1, "first seed")
	simSeed = flag.Uint64("sim.seed", 0, "run only this seed, with logs")
)

// world is a cluster on virtual time whose network and disks misbehave.
type world struct {
	t       *testing.T
	mu      sync.Mutex
	rng     *rand.Rand
	members []string
	nodes   map[string]*simNode
	cut     map[[2]string]bool // packets from the first to the second are lost
	calm    bool
	orac    *oracle
	acked   []string
	era     int  // goes up when power fails everywhere
	late    bool // disks are flushed now and then, not before each answer
	reads   int
	stats   map[string]int
	log     *slog.Logger
	errs    []string
}

type simNode struct {
	n      *Node
	disk   *memStorage
	state  *memState
	up     bool
	copies []saved
	lost   bool // came back with less than it had, and isn't ready again yet
}

type saved struct {
	disk  *memStorage
	state *memState
}

func (w *world) rnd(n int) int { w.mu.Lock(); defer w.mu.Unlock(); return w.rng.IntN(n) }
func (w *world) count(k string) {
	w.mu.Lock()
	w.stats[k]++
	w.mu.Unlock()
}
func (w *world) fail(f string, a ...any) {
	w.mu.Lock()
	w.errs = append(w.errs, fmt.Sprintf(f, a...))
	w.mu.Unlock()
}

// simNet is one process's view of the network. It dies with the process.
type simNet struct {
	w    *world
	self string
	n    *simNode
	disk *memStorage
}

func (s *simNet) open(from, to string) bool {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	return !s.w.cut[[2]string{from, to}]
}

func (s *simNet) delay() time.Duration {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	d := time.Duration(s.w.rng.IntN(5000)) * time.Microsecond
	if !s.w.calm && s.w.rng.IntN(60) == 0 {
		d += time.Duration(s.w.rng.IntN(5000)) * time.Millisecond // very late
	}
	return d
}

func call[Q, R any](s *simNet, ctx context.Context, peer string, q *Q, h func(*Node, *Q) (*R, error)) (*R, error) {
	type res struct {
		r   *R
		err error
	}
	ch := make(chan res, 2)
	times := 1
	if s.w.rnd(40) == 0 {
		times = 2 // sent twice, the second perhaps much later
	}
	for range times {
		d1, d2 := s.delay(), s.delay()
		go func() {
			if !s.open(s.self, peer) {
				return
			}
			time.Sleep(d1)
			s.w.mu.Lock()
			p := s.w.nodes[peer]
			target, up := p.n, p.up
			s.w.mu.Unlock()
			if !up {
				return
			}
			hist, has := s.n.n.History()
			if _, err := target.Meet(hist, has); err != nil {
				s.w.fail("%s refused %s: %v", peer, s.self, err)
				return
			}
			r, err := h(target, q)
			time.Sleep(d2)
			if s.open(peer, s.self) {
				ch <- res{r, err}
			}
		}()
	}
	select {
	case r := <-ch:
		return r.r, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *simNet) Prepare(c context.Context, p string, q *PrepareReq) (*PrepareResp, error) {
	return call(s, c, p, q, (*Node).HandlePrepare)
}
func (s *simNet) Append(c context.Context, p string, q *AppendReq) (*AppendResp, error) {
	return call(s, c, p, q, (*Node).HandleAppend)
}
func (s *simNet) Fetch(c context.Context, p string, q *FetchReq) (*FetchResp, error) {
	return call(s, c, p, q, (*Node).HandleFetch)
}
func (s *simNet) Confirm(c context.Context, p string, q *ConfirmReq) (*ConfirmResp, error) {
	return call(s, c, p, q, (*Node).HandleConfirm)
}
func (s *simNet) Ask(c context.Context, p string, q *AskReq) (*AskResp, error) {
	return call(s, c, p, q, (*Node).HandleAsk)
}
func (s *simNet) Snapshot(c context.Context, p string) (io.ReadCloser, error) {
	c, cancel := context.WithTimeout(c, 3*time.Second)
	defer cancel()
	b, err := call(s, c, p, &struct{}{}, func(n *Node, _ *struct{}) (*bytes.Buffer, error) {
		var b bytes.Buffer
		return &b, n.cfg.State.Snapshot(&b)
	})
	if err != nil {
		return nil, err
	}
	return io.NopCloser(b), nil
}

func (w *world) start(id string) {
	sn := w.nodes[id]
	node, err := New(Config{ID: id, Members: w.members, Storage: sn.disk, State: sn.state, KeepEntries: 15,
		Transport: &simNet{w: w, self: id, n: sn, disk: sn.disk}, Logger: w.log.With("m", id),
		RequestTimeout: time.Second, History: sn.disk.history, Founded: sn.disk.founded,
		Adopt: func(h string) error { sn.disk.history = h; return nil }})
	if err != nil {
		w.fail("start %s: %v", id, err)
		return
	}
	w.mu.Lock()
	sn.n, sn.up = node, true
	w.mu.Unlock()
	node.Start()
}

// crash ends a process at once: whatever it was doing, its disk keeps what was
// on it and nothing more.
func (w *world) crash(id string) {
	w.mu.Lock()
	sn := w.nodes[id]
	if !sn.up {
		w.mu.Unlock()
		return
	}
	sn.up = false
	w.mu.Unlock()
	oldDisk, oldState := sn.disk, sn.state
	oldDisk.kill()
	oldState.kill()
	sn.disk, sn.state = oldDisk.copy(), oldState.copy()
	// The state is written after the log, never before.
	go sn.n.Stop()
}

// powerCut ends a machine: what wasn't flushed may be gone. The state may have
// been written out later than the end of the log.
func (w *world) powerCut(id string) {
	sn := w.nodes[id]
	w.crash(id)
	state := sn.state.powerCut()
	if w.rnd(3) == 0 {
		state = sn.state.copy()
		state.Sync()
	}
	sn.disk, sn.state = sn.disk.powerCut(w.rnd), state
}

// blackout cuts the power everywhere. What no disk has is gone, and nothing
// else may be.
func (w *world) blackout() {
	w.mu.Lock()
	w.era++
	w.mu.Unlock()
	var newest Position
	var in *memStorage // whose log that is, nil for a state
	for _, m := range w.members {
		w.powerCut(m)
		if p := w.nodes[m].disk.Last(); newest.Less(p) {
			newest, in = p, w.nodes[m].disk
		}
		if p := w.nodes[m].state.Applied(); newest.Less(p) {
			newest, in = p, nil
		}
	}
	w.orac.mu.Lock()
	left := map[string]bool{}
	for i, e := range w.orac.entries {
		gone := i > newest.Index
		if in != nil && i > in.Base().Index && !gone {
			epoch, _ := in.EpochAt(i)
			gone = epoch != e.Epoch
		}
		if gone {
			delete(w.orac.entries, i)
		} else {
			left[string(e.Data)] = true
		}
	}
	left["from the copy"] = true
	w.orac.mu.Unlock()
	w.mu.Lock()
	had := len(w.acked)
	w.acked = slices.DeleteFunc(w.acked, func(id string) bool { return !left[id] })
	w.stats["gone in blackouts"] += had - len(w.acked)
	w.mu.Unlock()
	w.count("blackouts")
}

func (w *world) upNodes() (up []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, m := range w.members {
		if w.nodes[m].up {
			up = append(up, m)
		}
	}
	return up
}

// forgetful counts masters that don't vote for want of trusted data.
func (w *world) forgetful() int {
	c := 0
	for _, m := range w.members {
		sn := w.nodes[m]
		hs, ok, _ := sn.disk.Load()
		if sn.lost && sn.up && sn.n.Ready() {
			sn.lost = false
		}
		if !ok || hs.Recovering || sn.lost {
			c++
		}
	}
	return c
}

func (w *world) event(ctx context.Context) {
	id := w.members[w.rnd(len(w.members))]
	sn := w.nodes[id]
	if w.late && w.rnd(12) == 0 {
		if w.rnd(6) == 0 && w.forgetful() == 0 {
			w.log.Info("EVENT blackout")
			w.blackout()
			return
		}
		if w.forgetful() < (len(w.members)-1)/2 || sn.lost {
			w.log.Info("EVENT power cut", "id", id)
			w.count("power cuts")
			w.powerCut(id)
			sn.lost = true
			if w.rnd(3) > 0 {
				w.start(id)
			}
		}
		return
	}
	switch k := w.rnd(100); {
	case k < 35: // appointed, whoever else is
		if sn.up {
			n := sn.n
			go func() {
				if n.Activate(ctx) == nil {
					w.count("takeovers")
				}
			}()
		}
	case k < 40:
		if sn.up {
			sn.n.Deactivate()
		}
	case k < 60: // cut, one way or both, from one or all
		oneWay, all := w.rnd(2) == 0, w.rnd(2) == 0
		other := w.members[w.rnd(len(w.members))]
		w.count("cuts")
		w.mu.Lock()
		for _, m := range w.members {
			if m != id && (all || m == other) {
				w.cut[[2]string{id, m}] = true
				if !oneWay {
					w.cut[[2]string{m, id}] = true
				}
			}
		}
		w.mu.Unlock()
	case k < 78:
		w.mu.Lock()
		w.cut = map[[2]string]bool{}
		w.mu.Unlock()
	case k < 82: // remember a copy of the disk
		if sn.up {
			// The state first: a copy has to be one the process could start from.
			st := sn.state.copy()
			sn.copies = append(sn.copies, saved{sn.disk.copy(), st})
		}
	case k < 92:
		w.count("crashes")
		w.log.Info("EVENT crash", "id", id)
		w.crash(id)
		if w.rnd(3) > 0 {
			w.start(id)
		}
	default: // comes back with an old disk or an empty one
		w.log.Info("EVENT lose disk", "id", id, "forgetful", w.forgetful())
		if w.forgetful() >= (len(w.members)-1)/2 && !sn.lost {
			return // more lost disks at once than is promised
		}
		w.crash(id)
		if w.rnd(2) == 0 || len(sn.copies) == 0 {
			w.count("wiped")
			sn.lost = true
			sn.disk, sn.state = newMemStorage(), &memState{ids: map[string]bool{}, orac: w.orac}
		} else {
			c := sn.copies[w.rnd(len(sn.copies))]
			last := c.disk.Last()
			for _, m := range w.members {
				if m == id {
					continue
				}
				wit, ok := w.nodes[m].disk.Witness(id)
				if !ok || !(last.Less(wit.Last) || c.disk.hs.Promised < wit.Promised) {
					w.start(id)
					return // the gap the design admits to: nobody had heard yet
				}
			}
			w.count("restored old")
			sn.lost = true
			sn.disk, sn.state = c.disk.copy(), c.state.copy()
		}
		w.start(id)
	}
	for _, m := range w.members {
		if !w.nodes[m].up && w.rnd(4) == 0 {
			w.start(m)
		}
	}
}

func (w *world) client(ctx context.Context, name int) {
	for i := 0; ctx.Err() == nil; i++ {
		time.Sleep(time.Duration(w.rnd(20)) * time.Millisecond)
		up := w.upNodes()
		if len(up) == 0 {
			continue
		}
		id := up[w.rnd(len(up))]
		w.mu.Lock()
		n := w.nodes[id].n
		w.mu.Unlock()
		if _, ok := n.Active(); !ok {
			continue
		}
		if i%4 == 0 {
			w.mu.Lock()
			before, era := slices.Clone(w.acked), w.era
			w.mu.Unlock()
			c, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := n.ReadBarrier(c)
			cancel()
			w.mu.Lock()
			same := era == w.era
			w.mu.Unlock()
			if err == nil && same {
				st := n.cfg.State.(*memState)
				for _, id := range before {
					if !st.has(id) {
						w.fail("a read at %s missed %s, acknowledged before it", n.cfg.ID, id)
						break
					}
				}
				w.count("reads")
			}
			continue
		}
		id = fmt.Sprintf("c%d-%d", name, i)
		w.mu.Lock()
		era := w.era
		w.mu.Unlock()
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := n.Propose(c, []byte(id))
		cancel()
		if err == nil {
			w.mu.Lock()
			if era == w.era {
				w.acked = append(w.acked, id)
			}
			w.mu.Unlock()
		}
	}
}

func simulate(t *testing.T, seed uint64, size int, logs bool, total map[string]int) {
	synctest.Test(t, func(t *testing.T) {
		w := &world{t: t, rng: rand.New(rand.NewPCG(seed, 1)), nodes: map[string]*simNode{}, cut: map[[2]string]bool{},
			orac: &oracle{entries: map[uint64]Entry{}}, stats: map[string]int{}}
		var said bytes.Buffer
		w.log = slog.New(slog.NewTextHandler(&said, nil))
		if logs {
			w.log = slog.New(slog.NewTextHandler(os.Stderr, nil))
		}
		for i := range size {
			id := fmt.Sprintf("m%d", i+1)
			w.members = append(w.members, id)
			w.nodes[id] = &simNode{disk: newMemStorage(), state: &memState{ids: map[string]bool{}, orac: w.orac}}
		}
		if seed%3 == 0 { // rescued: the first has a copy, the others nothing
			at, m1 := Position{Epoch: 64 << 32, Index: 5000}, w.nodes["m1"]
			m1.disk.SaveHard(HardState{Promised: at.Epoch})
			m1.disk.Reset(at)
			m1.disk.history, m1.disk.founded = NewHistory(at, "x"), at
			m1.state.at, m1.state.ids["from the copy"] = at, true
			m1.state.Sync()
			w.acked = append(w.acked, "from the copy")
			w.count("rescued")
		}
		for _, m := range w.members {
			w.start(m)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		if w.late = seed%2 == 0; w.late {
			wg.Go(func() {
				for ctx.Err() == nil {
					time.Sleep(time.Duration(w.rnd(1500)) * time.Millisecond)
					w.mu.Lock()
					d := w.nodes[w.members[w.rng.IntN(size)]].disk
					w.mu.Unlock()
					d.flush()
				}
			})
		}
		for c := range 4 {
			wg.Add(1)
			go func() { defer wg.Done(); w.client(ctx, c) }()
		}
		time.Sleep(time.Second)
		w.nodes["m1"].n.Activate(ctx)
		for range 120 {
			w.event(ctx)
			time.Sleep(time.Duration(w.rnd(700)) * time.Millisecond)
		}

		// All well again: every acknowledged change has to be on every master.
		w.mu.Lock()
		w.cut, w.calm = map[[2]string]bool{}, true
		w.mu.Unlock()
		for _, m := range w.members {
			if !w.nodes[m].up {
				w.start(m)
			}
		}
		time.Sleep(10 * time.Second)
		cancel()
		wg.Wait()
		settled := false
		for try := 0; try < 60 && !settled; try++ {
			w.nodes[w.members[try%size]].n.Activate(context.Background())
			time.Sleep(3 * time.Second)
			settled = true
			var at uint64
			for _, m := range w.members {
				s := w.nodes[m].n.Status()
				if s.Mode != "active" && s.Mode != "following" || s.Applied == 0 || (at != 0 && s.Applied != at) {
					settled = false
				}
				at = s.Applied
			}
		}
		if !settled {
			for _, m := range w.members {
				w.fail("didn't settle: %+v (%v)", w.nodes[m].n.Status(), w.nodes[m].n.Failed())
			}
		}
		for _, m := range w.members {
			for _, id := range w.acked {
				if !w.nodes[m].state.has(id) {
					w.fail("LOST: %s was acknowledged and isn't on %s", id, m)
				}
			}
		}
		w.stats["acked"] += len(w.acked)
		for _, m := range w.members {
			w.nodes[m].n.Stop()
		}
		time.Sleep(time.Minute) // late messages
		for _, b := range append(w.orac.bad, w.errs...) {
			t.Errorf("seed %d: %s", seed, b)
		}
		if t.Failed() && !logs {
			// A run isn't repeated exactly by its seed.
			lines := strings.Split(said.String(), "\n")
			t.Logf("the last of its log:\n%s", strings.Join(lines[max(0, len(lines)-60):], "\n"))
		}
		for k, v := range w.stats {
			total[k] += v
		}
	})
}

// TestSimulated appoints active masters at random, several at a time, on a bad
// network, with masters crashing and coming back with old or empty disks.
func TestSimulated(t *testing.T) {
	total := map[string]int{}
	if *simSeed != 0 {
		simulate(t, *simSeed, 3+2*int(*simSeed%4/3), true, total)
		t.Log(total)
		return
	}
	const shards = 8
	var mu sync.Mutex
	t.Run("seeds", func(t *testing.T) {
		for shard := range uint64(shards) {
			t.Run(fmt.Sprint(shard), func(t *testing.T) {
				t.Parallel()
				mine := map[string]int{}
				for seed := *simFrom + shard; seed < *simFrom+uint64(*simRuns) && !t.Failed(); seed += shards {
					simulate(t, seed, 3+2*int(seed%4/3), false, mine)
				}
				mu.Lock()
				defer mu.Unlock()
				for k, v := range mine {
					total[k] += v
				}
			})
		}
	})
	t.Logf("%d runs from seed %d: %v", *simRuns, *simFrom, total)
}
