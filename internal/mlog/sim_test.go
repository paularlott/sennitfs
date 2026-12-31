package mlog

import (
	"bytes"
	"context"
	"errors"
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
	simTail = flag.Int("sim.tail", 60, "how many lines of its log a run that fails shows")
	simSeed = flag.Uint64("sim.seed", 0, "run only this seed, with logs")
)

// world is a cluster on virtual time whose network and disks misbehave.
type world struct {
	t       *testing.T
	mu      sync.Mutex
	rng     *rand.Rand
	members []string // all there are, whether they are masters or not
	nodes   map[string]*simNode
	cut     map[[2]string]bool // packets from the first to the second are lost
	losing  bool               // a change of the masters has to wait
	calm    bool
	orac    *oracle
	acked   []string
	era     int             // goes up when power fails everywhere
	intents map[string]bool // who is just being removed, or if false, added
	changes bool            // of who the masters are
	fills   bool            // disks have no room at times
	late    bool            // disks are flushed now and then, not before each answer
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
	addr   string
	list   []Member // its configuration
}

// at finds who has an address. mu is held.
func (w *world) at(addr string) string {
	for id, sn := range w.nodes {
		if sn.addr == addr {
			return id
		}
	}
	return ""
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

func call[Q, R any](s *simNet, ctx context.Context, to Member, q *Q, h func(*Node, *Q) (*R, error)) (*R, error) {
	type res struct {
		r   *R
		err error
	}
	ch := make(chan res, 2)
	s.w.mu.Lock()
	peer, era := s.w.at(to.Addr), s.w.era
	s.w.mu.Unlock()
	times := 1
	if s.w.rnd(40) == 0 {
		times = 2 // sent twice, the second perhaps much later
	}
	for range times {
		d1, d2 := s.delay(), s.delay()
		go func() {
			if peer == "" || !s.open(s.self, peer) {
				return
			}
			time.Sleep(d1)
			s.w.mu.Lock()
			p := s.w.nodes[peer]
			// With all machines off there is nothing that a message could be in.
			target, up := p.n, p.up && era == s.w.era
			s.w.mu.Unlock()
			if !up {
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

func (s *simNet) Prepare(c context.Context, p Member, q *PrepareReq) (*PrepareResp, error) {
	return call(s, c, p, q, (*Node).HandlePrepare)
}
func (s *simNet) Append(c context.Context, p Member, q *AppendReq) (*AppendResp, error) {
	return call(s, c, p, q, (*Node).HandleAppend)
}
func (s *simNet) Fetch(c context.Context, p Member, q *FetchReq) (*FetchResp, error) {
	return call(s, c, p, q, (*Node).HandleFetch)
}
func (s *simNet) Confirm(c context.Context, p Member, q *ConfirmReq) (*ConfirmResp, error) {
	return call(s, c, p, q, (*Node).HandleConfirm)
}
func (s *simNet) Ask(c context.Context, p Member, q *AskReq) (*AskResp, error) {
	return call(s, c, p, q, (*Node).HandleAsk)
}
func (s *simNet) Snapshot(c context.Context, p Member) (io.ReadCloser, error) {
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
	node, err := New(Config{ID: id, Addr: sn.addr, Founders: sn.list, Storage: sn.disk, State: sn.state, KeepEntries: 15,
		Transport: &simNet{w: w, self: id, n: sn, disk: sn.disk}, Logger: w.log.With("m", id),
		RequestTimeout: time.Second})
	if passing(err) {
		return // another time
	} else if err != nil {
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
	}
	w.mu.Lock()
	w.era++ // and what the last ones sent until then is gone too
	w.mu.Unlock()
	live := w.live()
	for _, m := range w.members {
		w.nodes[m].copies = nil // they may have what is gone from all the masters
		if _, ok := live.find(m); !ok {
			continue
		}
		if p := w.nodes[m].disk.Last(); newest.Less(p) {
			newest, in = p, w.nodes[m].disk
		}
		if p := w.nodes[m].state.Applied(); newest.Less(p) {
			newest, in = p, nil
		}
	}
	for _, m := range w.members {
		// One that only caught up, or was removed, may have what is gone from all
		// the masters. It has to begin anew.
		if sn := w.nodes[m]; newest.Less(sn.disk.Last()) || newest.Less(sn.state.Applied()) {
			w.count("outsiders wiped after blackouts")
			w.wipe(m)
		}
	}
	w.orac.mu.Lock()
	left := map[string]bool{"from the copy": true}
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

// sets are those that a node knows, or would after a start.
func (w *world) sets(id string) Sets {
	sn := w.nodes[id]
	disk := sn.disk.copy()
	disk.hang(false)
	disk.fill(false) // only to look at it
	n, err := New(Config{ID: id, Addr: sn.addr, Founders: sn.list, Storage: disk, State: sn.state.copy()})
	if err != nil {
		w.fail("the data of %s: %v", id, err)
		return nil
	}
	if k := n.known(); len(k) > 0 || n.founding.Members == nil {
		return k
	}
	return Sets{{Set: n.founding}}
}

// live are the sets that count, by what all together know.
func (w *world) live() Sets {
	var all []Sets
	upTo := uint64(0)
	for _, m := range w.members {
		if sn := w.nodes[m]; sn.up {
			upTo = max(upTo, sn.n.Status().Commit)
		} else {
			upTo = max(upTo, sn.state.Applied().Index)
		}
		if s := w.sets(m); len(s) > 0 && (s[0].At != Position{} || w.exists(m)) {
			all = append(all, s)
		}
	}
	return relevant(upTo, all...)
}

func (w *world) exists(id string) bool { _, ok, _ := w.nodes[id].disk.Load(); return ok }

func (w *world) allLost() (l []string) {
	for _, m := range w.members {
		if w.isLost(m) {
			l = append(l, m)
		}
	}
	return l
}

func (w *world) isLost(id string) bool {
	sn := w.nodes[id]
	hs, ok, _ := sn.disk.Load()
	if sn.lost && sn.up && sn.n.Ready() {
		sn.lost = false
	}
	return !ok || hs.Recovering || sn.lost
}

// hasNothing is for a master that never got an entry. Once the cluster has other
// masters than those it began with, it has to take itself for one that forgot.
func (w *world) hasNothing(id string) bool {
	sn := w.nodes[id]
	return sn.disk.Last() == (Position{}) && sn.state.Applied() == (Position{})
}

// untold returns the set before the newest committed one, as long as fewer than
// a majority know that it no longer counts. Until then nobody was told that the
// change is done.
func (w *world) untold(live Sets) (old Stated, ok bool) {
	if len(live) == 0 {
		return old, false
	}
	now, know := live[0], 0
	for _, m := range now.Set.Members {
		sn := w.nodes[m.ID]
		if hs, _, _ := sn.disk.Load(); !w.isLost(m.ID) && max(hs.Settled, sn.state.Applied().Index) >= now.At.Index {
			know++
		}
	}
	if know >= now.Set.majority() {
		return old, false
	}
	for _, m := range w.members {
		for _, x := range w.sets(m) {
			if x.At.Less(now.At) && (!ok || old.At.Less(x.At)) {
				old, ok = x, true
			}
		}
	}
	return old, ok
}

// mayLose says whether one more master may lose its data: fewer than half of
// each set that counts may have at once.
func (w *world) mayLose(id string) bool {
	if d := w.nodes[id].disk; w.nodes[id].lost && d.hs.Recovering && !d.hs.Tail {
		return true // it has nothing more to lose
	}
	count := w.live()
	if x, ok := w.untold(count); ok {
		count = append(count, x)
	}
	if len(count) > 0 {
		// Nor of one that is about to be: who is to vote for it was asked already.
		w.mu.Lock()
		for c := range w.intents {
			s := count.newest()
			if s.Members = slices.DeleteFunc(slices.Clone(s.Members), func(m Member) bool { return m.ID == c }); !w.intents[c] {
				s.Members = append(s.Members, Member{ID: c})
			}
			count = append(count, Stated{Set: s})
		}
		w.mu.Unlock()
	}
	for _, x := range count {
		c, in := 1, false
		for _, m := range x.Set.Members {
			if in = in || m.ID == id; m.ID != id && (w.isLost(m.ID) || x.At != (Position{}) && w.hasNothing(m.ID)) {
				c++
			}
		}
		if in && c > (len(x.Set.Members)-1)/2 {
			return false
		}
	}
	return true
}

// wipe gives a master an empty disk, and the present masters as its list.
func (w *world) wipe(id string) {
	sn := w.nodes[id]
	sn.lost = true
	live := w.live()
	sn.disk, sn.state = newMemStorage(), &memState{ids: map[string]bool{}, orac: w.orac}
	if len(live) == 0 || live[0].At == (Position{}) {
		return // there is no cluster yet, or it has only just begun
	}
	sn.list = nil
	for _, m := range live[0].Set.Members {
		if m.ID != id {
			sn.list = append(sn.list, Member{ID: m.ID, Addr: w.nodes[m.ID].addr})
		}
	}
	if w.rnd(2) == 0 {
		sn.list = append(sn.list, Member{ID: id, Addr: sn.addr})
	}
}

// noticed says whether everybody would tell that c isn't what id had last.
// Until they have heard, a copy that is a moment old can't be told from the
// newest: the gap the design admits to.
func (w *world) noticed(id string, c saved) bool {
	hs, last := c.disk.hs, c.disk.Last()
	if !hs.Numbered {
		return true // it knows itself that it can't rely on it
	}
	for _, m := range w.members {
		if m == id || !w.exists(m) {
			continue
		}
		wit, ok := w.nodes[m].disk.Witness(witnessOf(hs.Number))
		if ok && (last.Less(wit.Last) && hs.Gone.Less(wit.Last) || hs.Promised < wit.Promised) {
			continue
		}
		if k := w.sets(m); len(k) > 0 && !k.has(hs.Number) && hs.Number < k[0].Set.Next {
			continue
		}
		return false
	}
	return true
}

// found says whether all masters are where the cluster has them. If another
// moved before that, and they were restarted, none could find any.
func (w *world) found() bool {
	for _, x := range w.live() {
		for _, m := range x.Set.Members {
			if w.nodes[m.ID].addr != m.Addr {
				return false
			}
			// One that is behind may only know where another was. If it moves too,
			// it takes a third to bring them together, and that may lose its disk.
			for _, y := range w.sets(m.ID) {
				if slices.ContainsFunc(y.Set.Members, func(o Member) bool { return w.nodes[o.ID].addr != o.Addr }) {
					return false
				}
			}
		}
	}
	return true
}

// change adds or removes a master, or tells of one that has moved.
func (w *world) change(ctx context.Context) {
	for _, m := range w.members {
		w.mu.Lock()
		sn := w.nodes[m]
		n, up := sn.n, sn.up
		w.mu.Unlock()
		if !up {
			continue
		}
		if _, ok := n.Active(); !ok {
			continue
		}
		k, _ := n.Masters()
		s := k.Set
		id := w.members[w.rnd(len(w.members))]
		had, in := s.named(id)
		w.mu.Lock()
		addr := w.nodes[id].addr
		w.mu.Unlock()
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		w.mu.Lock()
		for w.losing { // one that is asked now may lose its disk before it is relied on
			w.mu.Unlock()
			time.Sleep(time.Millisecond)
			w.mu.Lock()
		}
		if _, busy := w.intents[id]; busy {
			w.mu.Unlock()
			return
		}
		w.intents[id] = in && had.Addr == addr
		w.mu.Unlock()
		w.log.Info("EVENT change", "id", id, "by", m, "remove", in && had.Addr == addr)
		defer func() {
			w.mu.Lock()
			delete(w.intents, id)
			w.mu.Unlock()
			w.log.Info("EVENT change over", "id", id)
		}()
		switch {
		case in && had.Addr != addr:
			if _, err := n.AddMaster(c, id, addr); err == nil {
				w.count("moved")
			}
		case in:
			err := n.RemoveMaster(c, id)
			if errors.Is(err, ErrSelf) {
				w.count("handed over")
				n.Deactivate()
				return
			}
			if err == nil {
				w.count("removed")
			}
		default:
			if _, err := n.AddMaster(c, id, addr); err == nil {
				w.count("added")
			}
		}
		return
	}
}

func (w *world) event(ctx context.Context) {
	// What mayLose allows has to hold until it is done.
	losing := func(yes bool) { w.mu.Lock(); w.losing = yes; w.mu.Unlock() }
	losing(true)
	defer losing(false)
	id := w.members[w.rnd(len(w.members))]
	sn := w.nodes[id]
	for _, m := range w.members {
		w.isLost(m)
	}
	if w.late && w.rnd(12) == 0 {
		none := true
		for _, m := range w.members {
			if _, in := w.live().find(m); in && w.isLost(m) {
				none = false
			}
		}
		if w.rnd(6) == 0 && none {
			w.log.Info("EVENT blackout")
			w.blackout()
			return
		}
		if w.mayLose(id) {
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
	if w.fills && w.rnd(6) == 0 {
		// One, or all at once, and then there is room again for all.
		bad, all, hangs := w.rnd(2) == 0, w.rnd(5) == 0, w.rnd(2) == 0
		w.log.Info("EVENT room", "id", id, "bad", bad, "hangs", hangs, "all", all)
		for _, m := range w.members {
			if m == id || all || !bad {
				w.nodes[m].disk.fill(bad && !hangs)
				w.nodes[m].disk.hang(bad && hangs)
			}
		}
		if bad && hangs {
			w.count("hanging disks")
		} else if bad {
			w.count("full disks")
		}
	}
	if w.changes && w.rnd(4) == 0 {
		go w.change(ctx)
	}
	if w.changes && w.rnd(60) == 0 && w.found() {
		w.log.Info("EVENT move", "id", id)
		w.crash(id)
		w.mu.Lock()
		sn.addr += "'"
		w.mu.Unlock()
		w.start(id)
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
		if !w.mayLose(id) {
			return // more lost disks at once than is promised
		}
		w.log.Info("EVENT lose disk", "id", id, "live", w.live(), "lost", w.allLost(), "nothing_more", w.nodes[id].lost)
		w.crash(id)
		if w.rnd(2) == 0 || len(sn.copies) == 0 {
			w.count("wiped")
			w.wipe(id)
		} else {
			c := sn.copies[w.rnd(len(sn.copies))]
			if !w.noticed(id, c) {
				w.start(id)
				return
			}
			w.count("restored old")
			sn.lost = true
			sn.disk, sn.state = c.disk.copy(), c.state.copy()
			if k := w.sets(id); len(k) > 0 && k.quorum(func(num uint32) bool { return num == sn.disk.hs.Number }) {
				// From when it was the only one, so it would ask nobody: one has to say
				// that it is old, as --recover-master does.
				sn.disk.hs.Recovering, sn.disk.hs.Tail = true, false
			}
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

func simulate(t *testing.T, seed uint64, logs bool, total map[string]int) {
	synctest.Test(t, func(t *testing.T) {
		w := &world{t: t, rng: rand.New(rand.NewPCG(seed, 1)), nodes: map[string]*simNode{}, intents: map[string]bool{}, cut: map[[2]string]bool{},
			orac: &oracle{entries: map[uint64]Entry{}}, stats: map[string]int{}}
		var said bytes.Buffer
		w.log = slog.New(slog.NewTextHandler(&said, nil))
		if logs {
			w.log = slog.New(slog.NewTextHandler(os.Stderr, nil))
		}
		founders := []int{3, 1, 3, 5}[seed/2%4]
		w.changes = seed%5 != 0 || founders == 1
		w.fills = seed%4 >= 2
		size := founders
		if w.changes {
			size = 7
		}
		var list []Member
		for i := range size {
			id := fmt.Sprintf("m%d", i+1)
			w.members = append(w.members, id)
			if i < founders {
				list = append(list, Member{ID: id, Addr: id})
			}
		}
		for _, id := range w.members {
			w.nodes[id] = &simNode{addr: id, list: list, disk: newMemStorage(), state: &memState{ids: map[string]bool{}, orac: w.orac}}
		}
		if seed%7 == 0 && w.changes { // rescued: the first has a copy, the others nothing
			m1 := w.nodes["m1"]
			m1.disk, m1.state = rescued(t, "m1", Position{5 * epochSlots, 1000}, Found(list))
			m1.state.orac, m1.state.ids["from the copy"] = w.orac, true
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
		time.Sleep(4 * time.Second)
		if seed%3 == 0 && founders > 1 && w.nodes["m2"].list != nil { // before anything is written
			w.count("restarted while empty")
			w.crash("m2")
			w.start("m2")
			time.Sleep(time.Duration(w.rnd(1500)) * time.Millisecond)
			if w.mayLose("m3") {
				w.crash("m3")
				w.wipe("m3")
				w.start("m3")
			}
		}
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
			w.nodes[m].disk.fill(false)
			w.nodes[m].disk.hang(false)
			if !w.nodes[m].up {
				w.start(m)
			}
		}
		time.Sleep(10 * time.Second)
		cancel()
		wg.Wait()
		// Whoever moved last may not be known to have.
		var masters []Member
		settled := false
		for try := 0; try < 100 && !settled; try++ {
			masters = w.live()[0].Set.Members
			id := masters[try%len(masters)].ID
			w.nodes[id].n.Activate(context.Background())
			for _, m := range masters {
				if addr := w.nodes[m.ID].addr; addr != m.Addr {
					c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					w.nodes[id].n.AddMaster(c, m.ID, addr)
					cancel()
				}
			}
			time.Sleep(3 * time.Second)
			settled = len(w.live()) == 1
			active := false // only one that is can tell that the end of the log is committed
			var at uint64
			for _, m := range masters {
				s := w.nodes[m.ID].n.Status()
				if s.Mode != "active" && s.Mode != "following" || s.Applied == 0 || (at != 0 && s.Applied != at) || w.nodes[m.ID].addr != m.Addr {
					settled = false
				}
				at, active = s.Applied, active || s.Mode == "active"
			}
			settled = settled && active
		}
		if !settled {
			w.fail("didn't settle with %+v", w.live())
			for _, m := range w.members {
				n := w.nodes[m].n
				w.fail("didn't settle: %+v (%v), lost %v, %+v, target %v, forgot %v", n.Status(), n.Failed(), w.nodes[m].lost, n.hs, n.target, n.forgot)
			}
		}
		for _, m := range masters {
			for _, id := range w.acked {
				if !w.nodes[m.ID].state.has(id) {
					w.fail("LOST: %s was acknowledged and isn't on %s: %+v", id, m.ID, w.nodes[m.ID].n.Status())
				}
			}
		}
		w.stats["acked"] += len(w.acked)
		w.orac.mu.Lock()
		w.stats["worked ahead"] += w.orac.ahead
		w.stats["in vain"] += w.orac.vain
		w.orac.mu.Unlock()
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
			t.Logf("the last of its log:\n%s", strings.Join(lines[max(0, len(lines)-*simTail):], "\n"))
		}
		for k, v := range w.stats {
			total[k] += v
		}
	})
}

// TestSimulated appoints active masters at random, several at a time, on a bad
// network, with masters crashing and coming back with old or empty disks, and
// being added and removed.
func TestSimulated(t *testing.T) {
	total := map[string]int{}
	if *simSeed != 0 {
		simulate(t, *simSeed, true, total)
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
					simulate(t, seed, false, mine)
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
