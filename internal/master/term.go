package master

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/journal"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/watch"
	"github.com/paularlott/sennitfs/internal/wire"
)

// term is what the active master knows and does besides the log. It starts
// empty when it takes over and ends with its epoch.
type term struct {
	m      *Master
	log    *slog.Logger
	epoch  uint64
	begun  time.Time
	ready  time.Time // when leases of the one before are over
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	hub     *watch.Hub // those told of changes
	owners  owners
	unsaved unsaved // parts that couldn't write their key files
	keeper  *journal.Keeper
	// own makes a change as the active master: m.own, but for tests.
	own func(ctx context.Context, op string, body, out any) error

	mu      sync.Mutex
	live    map[string]*live
	hellos  sync.Map // by server, a chan struct{} that is full while one is taken in
	scanned bool     // a full round was done

	scan    chan struct{} // asks for a round now
	bad     chan wire.Bad
	repairs chan struct{} // slots
	pace    pace

	jobsMu sync.Mutex
	jobs   map[meta.Hash]bool // chunks being worked on; true if to be looked at again after
	late   late
	bal    balance
	// toPlace are chunks with copies that belong elsewhere.
	toPlace toPlace
	hosts   map[uint64]string // by session, where it asks from
	watched watched           // for alerts

	statMu sync.Mutex
	stat   meta.RepairStatus
	mended *mended // since stat was counted
	// emptying are the servers that were being emptied when the last full round
	// began.
	emptying map[string]bool
}

// live is a chunk server as last heard.
type live struct {
	hello wire.Hello
	seen  time.Time
	ahead int64 // its clock of this one's, ns
	keyed bool  // it has a key of its own
	// checked is set once what this instance has was compared with the state.
	// Until then the copies on it don't count: a machine that lost power may
	// have lost some.
	checked bool
}

func (m *Master) startTerm(epoch uint64) {
	t := &term{m: m, log: m.log.With("epoch", epoch), epoch: epoch, begun: time.Now(), ready: time.Now().Add(watch.Over), live: map[string]*live{},
		scan: make(chan struct{}, 1), bad: make(chan wire.Bad, 1000), repairs: make(chan struct{}, m.cfg.Timing.Repairs),
		jobs: map[meta.Hash]bool{}, late: newLate(m.cfg.Timing.LateCopies), hosts: map[uint64]string{}, pace: pace{rate: float64(m.cfg.Timing.RepairRate)},
		toPlace: newToPlace(), bal: balance{pace: pace{rate: float64(m.cfg.Timing.BalanceRate)}, refused: map[diskKey]time.Time{}}}
	t.ctx, t.cancel = context.WithCancel(m.ctx)
	t.own = m.own
	fill := &watch.Filler{State: m.state, Do: func(ctx context.Context, op string, body any) error { return m.own(ctx, op, body, nil) }}
	t.hub = watch.NewHub(fill)
	t.keeper = t.newKeeper()
	t.hub.TakeIn = t.keeper.TakeIn
	m.adopt(t)
	m.term.Store(t)
	t.wg.Go(t.setup)
	t.wg.Go(t.sessions)
	t.wg.Go(t.purge)
	t.wg.Go(func() { t.snapshots(fill) })
	t.wg.Go(func() { t.lifecycle(fill) })
	t.wg.Go(t.trees)
	t.wg.Go(t.deleting)
	t.wg.Go(t.scanning)
	t.wg.Go(t.checkBad)
	t.wg.Go(t.finishing)
	t.wg.Go(t.recording)
	t.wg.Go(t.leveling)
	t.wg.Go(t.rekeying)
	t.wg.Go(t.balancing)
	t.wg.Go(t.placing)
	t.wg.Go(t.alerting)
	t.wg.Go(func() { t.keeper.Run(t.ctx) })
	t.wg.Go(func() { fill.Run(t.ctx, func(err error) { t.log.Warn("filling a cloned folder", "error", err) }) })
}

func (m *Master) stopTerm() {
	t := m.term.Swap(nil)
	if t == nil {
		return
	}
	t.cancel()
	t.wg.Wait()
}

func (t *term) view(fn func(*meta.View) error) error { return t.m.state.View(fn) }

// call makes a request to a chunk server.
func (t *term) call(addr, path string, limit time.Duration, in, out any) error {
	ctx, cancel := context.WithTimeout(t.ctx, limit)
	defer cancel()
	return t.m.cfg.Caller.Call(ctx, addr, path, in, out)
}

// setup makes a new cluster, or gives one the times that are configured now.
func (t *term) setup() {
	for {
		var i meta.Info
		var have meta.Timing
		want := t.m.cfg.Init.Timing
		if t.view(func(v *meta.View) error { i, have = v.Info(), v.Timing(); return nil }) == nil && i.ChunkSize != 0 {
			if have == want {
				return
			}
			if err := t.m.own(t.ctx, "timing", &meta.SetTiming{Timing: want}, nil); err != nil {
				t.log.Warn("changing how long things are kept", "error", err)
			} else {
				t.log.Info("how long things are kept was changed to what this master has configured")
			}
		} else if err := t.m.own(t.ctx, "init", &t.m.cfg.Init, nil); err != nil {
			t.log.Warn("setting up the cluster", "error", err)
		}
		if !sleep(t.ctx, 200*time.Millisecond) {
			return
		}
	}
}

func hostOf(addr string) string {
	h, _, _ := net.SplitHostPort(addr)
	return h
}

// hello takes in what a chunk server says of itself.
func (t *term) hello(ctx context.Context, h *wire.Hello) (draining []string, err error) {
	if h.Server.ID == "" || h.Server.Machine == "" {
		return nil, &meta.Error{Code: meta.Invalid, Text: "a chunk server needs a name and a machine"}
	}
	// One at a time of each server, or one that began before a newer one could end
	// after it.
	turn, _ := t.hellos.LoadOrStore(h.Server.ID, make(chan struct{}, 1))
	select {
	case turn.(chan struct{}) <- struct{}{}:
		defer func() { <-turn.(chan struct{}) }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// What an earlier run of it sent can arrive late, as when the network didn't
	// work meanwhile. It would be taken for the disks that it has now. Its clock may
	// have been set back, so this only counts while the newer run is heard.
	t.mu.Lock()
	l := t.live[h.Server.ID]
	late := l != nil && l.hello.Instance != h.Instance && h.Clock != 0 && h.Clock < l.hello.Clock && time.Since(l.seen) < t.m.cfg.Timing.Up
	t.mu.Unlock()
	if late {
		return nil, &meta.Error{Code: meta.Denied, Text: "there is a newer run of " + h.Server.ID}
	}
	var known *meta.Server
	near := []*meta.Server{&h.Server} // those with the same address
	if err := t.view(func(v *meta.View) error {
		for _, s := range v.Servers() {
			if s.ID == h.Server.ID {
				known = s
			} else if hostOf(s.Addr) == hostOf(h.Server.Addr) {
				near = append(near, s)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	rec := h.Server
	if known == nil {
		rec.Instance = h.Instance // nothing to compare
	} else {
		rec.Instance, rec.Draining, rec.DrainDisks = known.Instance, known.Draining, known.DrainDisks
		rec.Tags, rec.DiskTags = known.Tags, known.DiskTags
	}
	if known == nil || !reflect.DeepEqual(&rec, known) {
		if err := t.own(ctx, "server-put", &meta.PutServer{Server: rec}, nil); err != nil {
			return nil, err
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	l = t.live[h.Server.ID]
	if l == nil || l.hello.Instance != h.Instance {
		l = &live{checked: rec.Instance == h.Instance}
		t.live[h.Server.ID] = l
		t.forgive(h.Server.ID) // what failed on the run before needn't now
		t.log.Info("chunk server is up", "server", h.Server.ID, "addr", h.Server.Addr, "checked", l.checked)
		for _, x := range meta.OneHost(near) {
			t.log.Warn(x)
		}
	}
	who := wire.Who(ctx)
	l.hello, l.seen, l.keyed = *h, time.Now(), who != nil && !who.Cluster
	if h.Clock != 0 {
		l.ahead = h.Clock - l.seen.UnixNano()
	}
	if t.m.cfg.Routes != nil {
		t.m.cfg.Routes.Set(h.Server.Addr, h.Second)
	}
	return rec.DrainDisks, nil
}

// storage has the addresses on the storage network by the public ones, of the
// masters and chunk servers that are on it.
func (t *term) storage() map[string]string {
	out := t.m.storage()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.live {
		if l.hello.Second != "" {
			out[l.hello.Server.Addr] = l.hello.Second
		}
	}
	return out
}

// storage has those of the masters, as far as they are known here.
func (m *Master) storage() map[string]string {
	out := map[string]string{}
	m.peers.mu.Lock()
	defer m.peers.mu.Unlock()
	for _, p := range m.masters().Masters {
		second := m.peers.last[p.ID].st.Second
		if p.ID == m.cfg.ID {
			second = m.cfg.Second
		}
		if second != "" {
			out[p.Addr] = second
		}
	}
	return out
}

// where says what can be expected of a copy.
type where int

const (
	up   where = iota
	away       // its server or disk is missing, not for long yet
	gone
)

// place is a snapshot of all chunk servers.
type place struct {
	servers map[string]*server
	least   uint64 // a disk with less free is given nothing
}

type server struct {
	meta.Server
	where    where
	since    time.Time // when it was last heard from
	checked  bool
	instance string
	disks    map[string]meta.DiskStatus // that work
	unnamed  bool                       // a disk is broken and can't say which it is
	free     uint64                     // of the disk with the most
	total    uint64                     // of that disk
	// maintained: what is away is so on purpose, however long.
	maintained bool
}

// missed says whether a server was away for longer than the wait, also if that
// is for maintenance: saving what was written doesn't wait for it.
func (t *term) missed(s *server) bool {
	return s == nil || s.where == gone || s.where == away && time.Since(s.since) > t.m.cfg.Timing.DownWait
}

func (t *term) places() (*place, error) {
	p := &place{servers: map[string]*server{}, least: margin}
	var list []*meta.Server
	var maintained bool
	if err := t.view(func(v *meta.View) error { list, maintained = v.Servers(), v.Info().Maintenance; return nil }); err != nil {
		return nil, err
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range list {
		x := &server{Server: *s, since: t.begun, disks: map[string]meta.DiskStatus{}, maintained: maintained}
		if l := t.live[s.ID]; l != nil {
			x.since, x.checked, x.instance = l.seen, l.checked, l.hello.Instance
			for _, d := range l.hello.Disks {
				if d.Up {
					x.disks[d.ID] = d
					if !slices.Contains(x.DrainDisks, d.ID) {
						if d.Free >= x.free {
							x.free, x.total = d.Free, d.Total
						}
					}
				} else if d.ID == "" {
					x.unnamed = true
				}
			}
		} else {
			x.where = away
		}
		switch d := now.Sub(x.since); {
		case d > t.m.cfg.Timing.DownWait && !maintained:
			x.where = gone
		case d > t.m.cfg.Timing.Up:
			x.where = away
		}
		p.servers[s.ID] = x
	}
	return p, nil
}

func (p *place) of(c meta.Copy) (where, *server) {
	s := p.servers[c.Server]
	if s == nil {
		return gone, nil
	}
	if s.where != up {
		return s.where, s
	}
	if _, ok := s.disks[c.Disk]; !ok {
		return away, s
	}
	return up, s
}

// takers are the servers that chunks can be put on now, with what is free on all
// their disks that may be given some.
func (p *place) takers() (l []meta.Taker) {
	for _, s := range p.servers {
		free, room := uint64(0), false
		for id, d := range s.disks {
			if s.mayTake(id) && d.Free >= p.least {
				free, room = free+d.Free, true
			}
		}
		if room {
			l = append(l, meta.Taker{Address: meta.Address{ID: s.ID, Addr: s.Addr}, Machine: s.Machine, Free: free})
		}
	}
	return l
}

// choose picks n servers for a chunk on different machines, none of those in
// not nor any to avoid.
func (p *place) choose(h meta.Hash, n int, not map[string]bool, avoid []string) (out []*server) {
	l := slices.DeleteFunc(p.takers(), func(t meta.Taker) bool { return slices.Contains(avoid, t.ID) })
	for _, a := range meta.Choose(h, l, n, not) {
		out = append(out, p.servers[a.ID])
	}
	return out
}

// there returns the machines with a copy of a chunk that can be relied on now,
// and all with one on record. One that is away or not yet checked is as good as
// none.
func (p *place) there(c *meta.Chunk, avoid []string) (machines, recorded map[string]bool) {
	machines, recorded = map[string]bool{}, map[string]bool{}
	for _, x := range c.Copies {
		at, s := p.of(x)
		if s != nil {
			recorded[s.Machine] = true
		}
		if at == up && s.checked && !slices.Contains(avoid, s.ID) {
			machines[s.Machine] = true
		}
	}
	return machines, recorded
}

// relied sees that chunks a change uses unasked are stored well enough.
func (t *term) relied(r *meta.Rely) error {
	p, err := t.places()
	if err != nil {
		return err
	}
	var missing []meta.Hash
	if err := t.view(func(v *meta.View) error {
		b, ok := v.BucketByID(r.Bucket)
		if !ok {
			return &meta.Error{Code: meta.NoBucket}
		}
		for _, h := range r.Hashes {
			if c, ok := v.Chunk(h); ok {
				var there []meta.Copy
				for _, x := range c.Copies {
					if at, s := p.of(x); at == up && s.checked {
						there = append(there, x)
					}
				}
				if v.EnoughNow(there, b) {
					continue
				}
			}
			missing = append(missing, h)
		}
		return nil
	}); err != nil {
		return err
	}
	if len(missing) > 0 {
		return &meta.Error{Code: meta.NeedChunks, Text: "not stored on enough machines now", Chunks: missing}
	}
	return nil
}

func (t *term) allocate(q *meta.QAllocate) (*meta.Allocation, error) {
	if len(q.Chunks) > 4*meta.MaxPieces {
		return nil, &meta.Error{Code: meta.TooBig, Text: "chunks in one request"}
	}
	masters := t.m.room()
	if len(q.Chunks) > 0 && !q.Reserve && masters == mlog.None {
		return nil, noRoom()
	}
	p, err := t.places()
	if err != nil {
		return nil, err
	}
	if q.Reserve {
		p.least = 1
	}
	a, err := t.allocateOn(p, q)
	if meta.CodeOf(err) == meta.Unavailable {
		// Waiting helps when servers are away, and not when they are full.
		p.least = 0
		if _, e := t.allocateOn(p, q); e == nil {
			return nil, &meta.Error{Code: meta.Full, Text: "too few chunk servers have room"}
		}
	}
	if err != nil {
		return nil, err
	}
	a.Tight = masters != mlog.Enough || p.roomy() < a.Copies
	return a, nil
}

// low says whether so little is free of a disk that it may soon be full.
func low(free, total uint64) bool { return free < max(margin, min(1<<30, total/10)) }

// roomy is how many machines have a disk that won't be full soon.
func (p *place) roomy() int {
	l := map[string]bool{}
	for _, s := range p.servers {
		if s.where == up && !s.Draining && !low(s.free, s.total) {
			l[s.Machine] = true
		}
	}
	return len(l)
}

func (t *term) allocateOn(p *place, q *meta.QAllocate) (*meta.Allocation, error) {
	a := &meta.Allocation{Ticket: time.Now().UnixNano(), Servers: p.takers()}
	err := t.view(func(v *meta.View) error {
		a.Ticket = max(a.Ticket, v.Info().Now)
		b, ok := v.BucketByID(q.Bucket)
		if !ok {
			return &meta.Error{Code: meta.NoBucket}
		}
		a.Copies = b.Writes()
		if d := v.WantOf(b); !d.Plain() {
			a.Demand, a.Servers = &d, p.disksFor()
			for _, w := range q.Chunks {
				c, _ := v.Chunk(w.Hash)
				l, all := p.allotted(d, a.Copies, &w, c)
				if !all {
					return &meta.Error{Code: meta.Unavailable, Text: "not enough chunk servers or disks for the number of copies"}
				}
				a.Items = append(a.Items, meta.Placing{Servers: l})
			}
			return nil
		}
		for _, w := range q.Chunks {
			machines := map[string]bool{}
			for _, x := range w.Have {
				if s := p.servers[x.Server]; s != nil {
					machines[s.Machine] = true
				}
			}
			recorded := map[string]bool{}
			if c, ok := v.Chunk(w.Hash); ok && !w.Force {
				var m map[string]bool
				m, recorded = p.there(c, w.Avoid)
				maps.Copy(machines, m)
			}
			var pl meta.Placing
			if missing := b.Writes() - len(machines); missing > 0 {
				// A second copy on a machine with a recorded one would not
				// count, so those come last.
				not := map[string]bool{}
				for k := range machines {
					not[k] = true
				}
				for k := range recorded {
					not[k] = true
				}
				l := p.choose(w.Hash, missing, not, w.Avoid)
				if len(l) < missing {
					for _, s := range l {
						machines[s.Machine] = true
					}
					l = append(l, p.choose(w.Hash, missing-len(l), machines, w.Avoid)...)
				}
				if len(l) < missing {
					// One that just failed is better than none.
					for _, s := range l {
						machines[s.Machine] = true
					}
					l = append(l, p.choose(w.Hash, missing-len(l), machines, nil)...)
				}
				if len(l) < missing {
					return &meta.Error{Code: meta.Unavailable, Text: "not enough chunk servers for the number of copies"}
				}
				for _, s := range l {
					pl.Servers = append(pl.Servers, meta.Address{ID: s.ID, Addr: s.Addr})
				}
			}
			a.Items = append(a.Items, pl)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

// reachable leaves the addresses of chunk servers that are down out of an
// answer, so nobody waits for them, except for chunks that are nowhere else.
func (t *term) reachable(r *meta.PiecesReply) error {
	p, err := t.places()
	if err != nil {
		return err
	}
	all := r.Servers
	r.Servers = map[string]string{}
	for id, addr := range all {
		if s := p.servers[id]; s != nil && s.where == up {
			r.Servers[id] = addr
		}
	}
	places := r.Places
	for _, f := range r.Also {
		places = append(places[:len(places):len(places)], f.Places...)
	}
	for _, x := range places {
		x.Chunks(func(_ meta.Hash, copies []meta.Copy) {
			if !slices.ContainsFunc(copies, func(c meta.Copy) bool { at, _ := p.of(c); return at == up }) {
				for _, c := range copies {
					if a, ok := all[c.Server]; ok {
						r.Servers[c.Server] = a
					}
				}
			}
		})
	}
	return nil
}

// pace spreads bytes over time.
type pace struct {
	mu   sync.Mutex
	rate float64
	next time.Time
}

func (p *pace) take(ctx context.Context, n int) bool {
	p.mu.Lock()
	now := time.Now()
	if p.next.Before(now) {
		p.next = now
	}
	wait := p.next.Sub(now)
	p.next = p.next.Add(time.Duration(float64(n) / p.rate * 1e9))
	p.mu.Unlock()
	return wait <= 0 || sleep(ctx, wait)
}

// ---- sessions, removed files

// logNow is the time commands will be given, as far as is known.
func logNow(v *meta.View) int64 { return max(time.Now().UnixNano(), v.Info().Now) }

func (t *term) sessions() {
	// The session of a server that couldn't reach a master meanwhile gets its
	// full time from when this one took over.
	begun := time.Now().UnixNano()
	for sleep(t.ctx, 2*time.Second) {
		var over []*meta.Session
		t.view(func(v *meta.View) error {
			now := logNow(v)
			for _, s := range v.Sessions() {
				if now-max(s.Renewed, begun) > v.Timing().Session {
					over = append(over, s)
				}
			}
			return nil
		})
		for _, s := range over {
			t.log.Info("a session wasn't renewed and ends", "gateway", s.Gateway, "kind", s.Kind)
			if err := t.m.own(t.ctx, "session-end", &meta.EndSession{ID: s.ID, Renewed: s.Renewed}, nil); err != nil {
				break
			}
		}
	}
}

func (t *term) purge() {
	const least, most = 2 * time.Second, time.Minute
	for wait := least; sleep(t.ctx, wait); {
		for {
			var list []uint64
			wait = least
			t.view(func(v *meta.View) error {
				now, until := logNow(v), int64(0)
				// All that is kept is read for this, which may be a great many
				// files for an hour. So not before one can be due.
				list, until = v.Purging(now, 500)
				wait = min(max(time.Duration(until-now), least), most)
				return nil
			})
			failed := false
			if len(list) > 0 {
				if err := t.m.own(t.ctx, "purge", &meta.Purge{Ino: list[0], Also: list[1:]}, nil); err != nil {
					t.log.Warn("purging removed files", "first", list[0], "error", err)
					failed = true
					wait = least
				}
			}
			if len(list) == 0 || failed || !sleep(t.ctx, 20*time.Millisecond) {
				break
			}
		}
	}
}

// deleting has chunk servers delete what was condemned long enough ago.
func (t *term) deleting() {
	every := min(max(t.m.cfg.Timing.DeleteWait/10, time.Second), 30*time.Second)
	next := map[string]int64{} // when there can be something for a server again
	for sleep(t.ctx, every) {
		p, err := t.places()
		if err != nil {
			continue
		}
		var now int64
		if t.view(func(v *meta.View) error { now = logNow(v); return nil }) != nil {
			continue
		}
		for id, s := range p.servers {
			if s.where == up && now >= next[id] {
				next[id] = t.deleteOn(s)
			}
		}
	}
}

// deleteOn does it on one server, and returns before when there is nothing else
// to delete on it: going through hundreds of thousands takes a while. The time of
// the log never goes back, so nothing condemned later can be due before.
func (t *term) deleteOn(s *server) (next int64) {
	wait := int64(t.m.cfg.Timing.DeleteWait)
	if t.view(func(v *meta.View) error { next = v.Info().Now + wait; return nil }) != nil {
		return 0
	}
	again := false // some that are due are still there
	defer func() {
		if again {
			next = 0
		}
	}()
	var after *meta.Stamp
	for t.ctx.Err() == nil {
		var list []meta.Condemned
		var now int64
		if t.view(func(v *meta.View) error { list, now = v.CondemnedOn(s.ID, after, 200), logNow(v); return nil }) != nil {
			return 0
		}
		if len(list) == 0 {
			return next
		}
		after = &list[len(list)-1].Stamp
		req := &wire.DeleteChunks{Epoch: t.epoch}
		sizes := map[meta.Stamp]uint32{}
		for _, c := range list {
			if now-c.At < wait {
				next = min(next, c.At+wait)
			} else {
				sizes[c.Stamp] = c.Size
				req.Items = append(req.Items, wire.Item{Hash: c.Hash, Copy: meta.Copy{Server: s.ID, Disk: c.Disk, Stamp: c.Stamp}})
			}
		}
		if len(req.Items) == 0 {
			continue
		}
		var v wire.Verified
		if err := t.call(s.Addr, "/chunks/delete", time.Minute, req, &v); err != nil || len(v.States) != len(req.Items) {
			t.log.Warn("deleting condemned chunks", "server", s.ID, "error", err)
			return 0
		}
		done := &meta.Deleted{}
		for i, x := range req.Items {
			if v.States[i] == wire.Missing {
				done.Copies = append(done.Copies, meta.Receipt{Hash: x.Hash, Copy: x.Copy})
			}
		}
		again = again || len(done.Copies) < len(req.Items)
		if len(done.Copies) > 0 {
			if err := t.m.own(t.ctx, "deleted", done, nil); err != nil {
				return 0
			}
			t.bal.mu.Lock()
			for _, x := range done.Copies {
				t.bal.went = append(t.bal.went, change{diskKey{s.ID, x.Copy.Disk}, float64(sizes[x.Copy.Stamp]), time.Now()})
			}
			// With evening out not running, nothing else empties it.
			if len(t.bal.went) > 1_000_000 {
				t.bal.went = nil
			}
			t.bal.mu.Unlock()
		}
	}
	return 0
}
