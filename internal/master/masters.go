package master

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/wire"
)

// masters is who the masters are, as far as is certain here.
func (m *Master) masters() *wire.MasterList {
	s, _ := m.node.Masters()
	l := &wire.MasterList{Cluster: s.Set.Cluster, Epoch: s.At.Epoch, Index: s.At.Index}
	for _, x := range s.Set.Members {
		l.Masters = append(l.Masters, wire.Peer{ID: x.ID, Addr: x.Addr})
	}
	return l
}

// tell passes on who the masters are when that changed, and says whether this is
// the only one.
func (m *Master) tell() (alone bool) {
	s, ok := m.node.Masters()
	if !ok {
		return false
	}
	named := func(l []mlog.Member, id string) bool {
		return slices.ContainsFunc(l, func(x mlog.Member) bool { return x.ID == id })
	}
	if s.At != m.told.At || m.told.Set.Members == nil {
		for _, x := range m.told.Set.Members {
			if !named(s.Set.Members, x.ID) {
				m.elect.Forget(x.ID)
			}
		}
		m.elect.Size(len(s.Set.Members))
		if m.told = s; m.cfg.Directory != nil {
			m.cfg.Directory.Told(m.masters())
		}
	}
	return len(s.Set.Members) == 1 && named(s.Set.Members, m.cfg.ID)
}

// withdraw lets another be chosen.
func (m *Master) withdraw() { m.away.Store(time.Now().Add(m.cfg.Timing.Withdraw).UnixNano()) }

// handOver has another master take over at once, the one with most of the log
// first. This one goes on until then. Waiting for an election would do with
// three masters, but of two both have to stand for one to be chosen.
func (m *Master) handOver(ctx context.Context) error {
	m.log.Info("to be removed: handing over to another master")
	m.withdraw()
	has := m.node.Status().Match
	l := m.masters().Masters
	slices.SortStableFunc(l, func(a, b wire.Peer) int { return cmp.Compare(has[b.ID], has[a.ID]) })
	for _, p := range l {
		if p.ID == m.cfg.ID {
			continue
		}
		err := m.cfg.Caller.Call(ctx, p.Addr, "/master/takeover", struct{}{}, nil)
		if err == nil {
			return &meta.Error{Code: meta.NotActive, Text: p.ID}
		}
		m.log.Warn("handing over", "to", p.ID, "error", err)
	}
	m.away.Store(0)
	return &meta.Error{Code: meta.Unavailable, Text: "no other master could take over"}
}

// takeOver is asked for by the active master, when it is to go.
func (m *Master) takeOver(ctx context.Context) error {
	if err := m.node.Activate(ctx); err != nil {
		return m.fails(err)
	}
	select {
	case m.poke <- struct{}{}:
	default:
	}
	return nil
}

// change adds or removes a master. Unavailable means to ask again.
func (m *Master) change(ctx context.Context, c *wire.ChangeMasters) (*wire.ChangedMasters, error) {
	if _, err := m.willing(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var behind uint64
	var err error
	if c.Remove != "" {
		err = m.node.RemoveMaster(ctx, c.Remove)
	} else {
		behind, err = m.node.AddMaster(ctx, c.Add.ID, c.Add.Addr)
	}
	switch {
	case err == nil:
		return &wire.ChangedMasters{Done: true}, nil
	case errors.Is(err, mlog.ErrSelf):
		return nil, m.handOver(ctx)
	case errors.Is(err, context.DeadlineExceeded) && behind > 0:
		return &wire.ChangedMasters{Behind: behind}, nil
	case errors.Is(err, mlog.ErrNotActive), errors.Is(err, mlog.ErrLater), errors.Is(err, mlog.ErrUnknown), errors.Is(err, context.DeadlineExceeded):
		return nil, m.fails(err)
	}
	return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
}
