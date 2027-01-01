package master

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/version"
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

// watchPeers asks the other masters how they are. Those that aren't active only
// need to know which address the others have on the storage network.
func (m *Master) watchPeers() {
	for sleep(m.ctx, time.Second) {
		if m.term.Load() == nil && m.cfg.Routes == nil {
			continue
		}
		var wg sync.WaitGroup
		for _, p := range m.masters().Masters {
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
					if m.cfg.Routes != nil {
						m.cfg.Routes.Set(p.Addr, s.Second)
					}
				}
			})
		}
		wg.Wait()
	}
}

func (t *term) status() (*meta.Status, error) {
	s := &meta.Status{Members: t.m.elect.List(), Work: meta.Work{Instance: t.m.instance, Uptime: int64(time.Since(t.m.started)),
		Queries: t.m.queries.Load(), Changes: t.m.changes.Load()}}
	keyed, err := t.keyed()
	if err != nil {
		return nil, err
	}
	s.Members = append(s.Members, slices.DeleteFunc(keyed, func(x meta.MemberStatus) bool {
		return slices.ContainsFunc(s.Members, func(o meta.MemberStatus) bool { return o.ID == x.ID && o.State == "Alive" })
	})...)
	own, masters := t.m.node.Status(), t.m.masters().Masters
	own.Second = t.m.cfg.Second
	t.m.peers.mu.Lock()
	for _, p := range masters {
		x := meta.MasterStatus{ID: p.ID, Addr: p.Addr}
		seen, ok := peerSeen{own, time.Now()}, true
		if p.ID != t.m.cfg.ID {
			seen, ok = t.m.peers.last[p.ID]
		}
		if ok {
			since := time.Since(seen.at)
			x.Mode, x.Epoch, x.LastIndex, x.Applied = seen.st.Mode, seen.st.Promised, seen.st.Last.Index, seen.st.Applied
			x.Disk, x.Second = int(seen.st.Room), seen.st.Second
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
			// A copy of the disks, as others may be reading what was told before.
			s.Servers[i].DiskStats, s.Servers[i].Second, s.Servers[i].Traffic = slices.Clone(l.hello.Disks), l.hello.Second, l.hello.Traffic
			s.Servers[i].Version, s.Servers[i].ClockBy = l.hello.Version, l.ahead
			if !s.Servers[i].Up {
				for k := range s.Servers[i].DiskStats {
					s.Servers[i].DiskStats[k].Up = false
				}
			}
		}
	}
	t.mu.Unlock()
	s.Repair = t.repairStatus()
	t.jobsMu.Lock()
	s.Repair.Waiting = uint64(len(t.late.on))
	t.jobsMu.Unlock()
	t.balanced(s)
	s.Stuck = t.keeper.Stuck()
	if s.Space, err = t.space(p, s); err != nil {
		return nil, err
	}
	s.Level, s.Behind, s.Guests = version.Level(), t.behind(), t.m.guests.list()
	s.ClusterKeys = t.m.cfg.Keys.IDs()
	if s.KeyChange, err = t.keyChange(s); err != nil {
		return nil, err
	}
	t.told(s)
	return s, nil
}
