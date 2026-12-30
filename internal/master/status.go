package master

import (
	"context"
	"sync"
	"time"

	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/mlog"
)

// peers is what the other masters last said of themselves.
type peers struct {
	mu   sync.Mutex
	last map[string]peerSeen
}

type peerSeen struct {
	st mlog.Status
	at time.Time
}

func (m *Master) watchPeers() {
	for sleep(m.ctx, time.Second) {
		waits := m.term.Load() == nil
		if waits && (!m.node.Ready() || m.elect.Leader() != "") {
			m.alone.Store(false)
			continue
		}
		asked := time.Now()
		var wg sync.WaitGroup
		for _, p := range m.cfg.Masters {
			if p.ID == m.cfg.ID {
				continue
			}
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
				defer cancel()
				var s mlog.Status
				if m.cfg.Caller.Call(ctx, p.Addr, "/master/ping", struct{}{}, &s) == nil {
					m.peers.mu.Lock()
					if m.peers.last == nil {
						m.peers.last = map[string]peerSeen{}
					}
					m.peers.last[p.ID] = peerSeen{s, time.Now()}
					m.peers.mu.Unlock()
				}
			})
		}
		wg.Wait()
		m.alone.Store(waits && m.nobodyElse(asked))
	}
}

// nobodyElse says whether this master, which is ready, has to go on without an
// election: gossip needs a majority that is ready, and the others only get there
// by copying from an active one. So it is after a rescue, and when most masters
// lost the end of their logs. Of several that are ready the first goes on. It
// still needs a majority's promise, so nothing depends on this being right.
func (m *Master) nobodyElse(since time.Time) bool {
	m.peers.mu.Lock()
	defer m.peers.mu.Unlock()
	behind, before := 0, true
	for _, p := range m.cfg.Masters {
		if p.ID == m.cfg.ID {
			before = false
			continue
		}
		s := m.peers.last[p.ID]
		if s.at.Before(since) {
			continue
		}
		switch s.st.Mode {
		case "recovering":
			behind++
		case "following", "taking over", "active":
			if before {
				return false
			}
		}
	}
	return len(m.cfg.Masters)-behind <= len(m.cfg.Masters)/2
}

func (t *term) status() (*meta.Status, error) {
	s := &meta.Status{Members: t.m.elect.List(), Work: meta.Work{Instance: t.m.instance, Uptime: int64(time.Since(t.m.started)),
		Queries: t.m.queries.Load(), Changes: t.m.changes.Load()}}
	own := t.m.node.Status()
	t.m.peers.mu.Lock()
	for _, p := range t.m.cfg.Masters {
		x := meta.MasterStatus{ID: p.ID, Addr: p.Addr}
		seen, ok := peerSeen{own, time.Now()}, true
		if p.ID != t.m.cfg.ID {
			seen, ok = t.m.peers.last[p.ID]
		}
		if ok {
			since := time.Since(seen.at)
			x.Mode, x.Epoch, x.LastIndex, x.Applied = seen.st.Mode, seen.st.Promised, seen.st.Last.Index, seen.st.Applied
			x.Reachable, x.SecondsSinceSeen = since < 5*time.Second, since.Seconds()
		} else {
			x.Mode, x.SecondsSinceSeen = "not heard from", time.Since(t.begun).Seconds()
		}
		s.Masters = append(s.Masters, x)
	}
	t.m.peers.mu.Unlock()

	p, err := t.places()
	if err != nil {
		return nil, err
	}
	if err := t.view(func(v *meta.View) error {
		s.Info, s.Locked = v.Info(), v.Locked(meta.MaxLocked)
		for _, r := range v.Servers() {
			x := p.servers[r.ID]
			if x == nil {
				continue
			}
			ss := meta.ServerStatus{Server: *r, Up: x.where == up}
			if !ss.Up {
				ss.DownFor = time.Since(x.since).Seconds()
			}
			s.Servers = append(s.Servers, ss)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	t.mu.Lock()
	for i := range s.Servers {
		if l := t.live[s.Servers[i].ID]; l != nil {
			s.Servers[i].DiskStats, s.Servers[i].Second, s.Servers[i].Traffic = l.hello.Disks, l.hello.Second, l.hello.Traffic
			if !s.Servers[i].Up {
				for k := range s.Servers[i].DiskStats {
					s.Servers[i].DiskStats[k].Up = false
				}
			}
		}
	}
	t.mu.Unlock()
	t.statMu.Lock()
	s.Repair = t.stat
	t.statMu.Unlock()
	t.jobsMu.Lock()
	s.Repair.Waiting = uint64(len(t.late.on))
	t.jobsMu.Unlock()
	t.balanced(s)
	return s, nil
}
