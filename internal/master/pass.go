package master

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/watch"
	"github.com/paularlott/sennitfs/internal/wire"
)

// An active master that is to stop hands over to another. Its requests wait
// while it does, for some milliseconds. The next one is told what only the active
// one knows: who has which lease, and which chunk servers are there. So it can
// answer at once, and what mounts and gateways have in memory stays good.
//
// Leases are what makes this delicate. One that takes over otherwise waits until
// all given before must be over. It only needn't if it knows them all. That is so
// if its log, before its own first entry, ends where that of the one that handed
// over did: another that was active in between would have put an entry there. And
// who hands over gives no lease afterwards, as active in that epoch it never is
// again.
//
// If anything of this doesn't work out, it is as if the active master had failed.

// passed is what one is told when it is to take over. It is empty from one that
// only wants to be rid of it.
type passed struct {
	Last     mlog.Position
	Watchers []watch.Passed
	Servers  []passedServer
}

type passedServer struct {
	Hello          wire.Hello
	Age            time.Duration
	Keyed, Checked bool
	Version        string
}

const (
	// drainFor is how long requests that were begun may take to end.
	drainFor = 500 * time.Millisecond
	// passFor is how long the next one may take.
	passFor = 3 * time.Second
)

// gate counts the requests being answered, and holds up others while it is shut.
type gate struct {
	mu   sync.Mutex
	n    int
	shut chan struct{} // closed when it opens again
	idle chan struct{} // closed when the last one has left
}

func (g *gate) enter(ctx context.Context) error {
	for {
		g.mu.Lock()
		shut := g.shut
		if shut == nil {
			g.n++
			g.mu.Unlock()
			return nil
		}
		g.mu.Unlock()
		select {
		case <-shut:
		case <-ctx.Done():
			// Nothing was done, but where to ask instead isn't known yet.
			return &meta.Error{Code: meta.NotActive}
		}
	}
}

func (g *gate) left() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n--; g.n == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// close holds up new requests and waits for the others. It returns whether they
// ended in time. Either way open has to be called.
func (g *gate) close(most time.Duration) bool {
	g.mu.Lock()
	g.shut = make(chan struct{})
	if g.n == 0 {
		g.mu.Unlock()
		return true
	}
	idle := make(chan struct{})
	g.idle = idle
	g.mu.Unlock()
	select {
	case <-idle:
		return true
	case <-time.After(most):
		g.mu.Lock()
		defer g.mu.Unlock()
		done := g.idle == nil
		g.idle = nil
		return done
	}
}

func (g *gate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	close(g.shut)
	g.shut = nil
}

// Leave is to be called before a master is stopped, while it still answers. If it
// is the active one, another takes over.
func (m *Master) Leave() {
	m.withdraw()
	if _, active := m.node.Active(); !active || len(m.masters().Masters) < 2 {
		return
	}
	if err := m.handOver(context.Background()); meta.CodeOf(err) != meta.NotActive {
		m.log.Warn("stopping, and no other master took over yet", "error", err)
	}
}

// handOver has another master take over at once. When one did, the error says so
// and names it.
func (m *Master) handOver(ctx context.Context) error {
	m.withdraw()
	done := make(chan error, 1)
	select {
	case m.leave <- done: // to lead, which nobody else starts or ends a term beside
		return <-done
	case <-m.ctx.Done():
	case <-ctx.Done():
	}
	return &meta.Error{Code: meta.Unavailable, Text: "this master is busy or stopping"}
}

// pass hands over to the master that has most of the log, or the next that can.
func (m *Master) pass() error {
	epoch, active := m.node.Active()
	if !active {
		return m.notActive()
	}
	has := m.node.Status().Match
	l := slices.DeleteFunc(m.masters().Masters, func(p wire.Peer) bool {
		if p.ID == m.cfg.ID {
			return true
		}
		ctx, cancel := context.WithTimeout(m.ctx, drainFor)
		defer cancel()
		return m.cfg.Caller.Call(ctx, p.Addr, "/master/ping", struct{}{}, nil) != nil
	})
	if len(l) == 0 {
		m.away.Store(0)
		return &meta.Error{Code: meta.Unavailable, Text: "no other master answers"}
	}
	slices.SortStableFunc(l, func(a, b wire.Peer) int { return cmp.Compare(has[b.ID], has[a.ID]) })

	began := time.Now()
	drained := m.gate.close(drainFor)
	defer m.gate.open()
	p := &passed{}
	if t := m.term.Load(); t != nil && t.epoch == epoch && drained && time.Now().After(t.ready) {
		// First its own work ends, so that nothing more comes to the log.
		t.cancel()
		t.wg.Wait()
		if last, ok := m.settled(); ok {
			p.Last, p.Watchers, p.Servers = last, t.hub.Freeze(), t.known()
		}
	}
	m.stopTerm()
	for _, to := range l {
		ctx, cancel := context.WithTimeout(m.ctx, passFor)
		err := m.cfg.Caller.Call(ctx, to.Addr, "/master/takeover", p, nil)
		cancel()
		if err == nil {
			m.log.Info("handed over", "to", to.ID, "watchers", len(p.Watchers), "took", time.Since(began).Round(time.Millisecond))
			// It says itself that it is active, but that may not have come here yet.
			m.node.Deactivate()
			return &meta.Error{Code: meta.NotActive, Text: to.ID}
		}
		m.log.Warn("handing over", "to", to.ID, "error", err)
	}
	// It may still take over with what it was told. So this one mustn't be active
	// in the same epoch again.
	m.node.Deactivate()
	m.away.Store(0)
	return &meta.Error{Code: meta.Unavailable, Text: "no other master could take over"}
}

// settled returns the end of the log once all of it is in the state.
func (m *Master) settled() (mlog.Position, bool) {
	for until := time.Now().Add(drainFor); ; {
		s := m.node.Status()
		if s.Applied == s.Last.Index {
			return s.Last, s.Last.Epoch != 0
		}
		if time.Now().After(until) || !sleep(m.ctx, time.Millisecond) {
			return mlog.Position{}, false
		}
	}
}

// known returns the chunk servers as they are passed on.
func (t *term) known() (l []passedServer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.live {
		l = append(l, passedServer{Hello: x.hello, Age: time.Since(x.seen), Keyed: x.keyed, Checked: x.checked, Version: x.version})
	}
	return l
}

// takeOver is asked for by the active master, when it is to go.
func (m *Master) takeOver(ctx context.Context, p *passed) error {
	if p.Last != (mlog.Position{}) {
		m.heir.Store(p)
	}
	if err := m.node.Activate(ctx); err != nil {
		return m.fails(err)
	}
	select {
	case m.poke <- struct{}{}:
	default:
	}
	// Others are sent here once this has returned.
	for until := time.Now().Add(time.Second); m.term.Load() == nil && time.Now().Before(until); {
		if !sleep(ctx, time.Millisecond) {
			break
		}
	}
	return nil
}

// adopt has a new term go on with what the master before told, if it did and
// nobody was active in between.
func (m *Master) adopt(t *term) {
	p := m.heir.Swap(nil)
	if p == nil || m.node.From() != p.Last {
		return
	}
	t.hub.Adopt(p.Watchers, p.Last.Index)
	t.ready = t.begun
	for _, x := range p.Servers {
		t.live[x.Hello.Server.ID] = &live{hello: x.Hello, seen: time.Now().Add(-x.Age), keyed: x.Keyed, checked: x.Checked, version: x.Version}
	}
	t.log.Info("taken over from one that handed over", "watchers", len(p.Watchers), "servers", len(p.Servers))
}
