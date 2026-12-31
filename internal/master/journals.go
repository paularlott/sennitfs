package master

import (
	"context"
	"crypto/rand"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/journal"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// takeAll takes in all journals there are, for a copy of the state: they are on the
// chunk servers, where they are deleted once they were taken in, and what is only
// in them wouldn't be in the copy.
func (t *term) takeAll(ctx context.Context) (*wire.Settled, error) {
	var l []*meta.Journal
	if err := t.view(func(v *meta.View) error { l = v.Journals(); return nil }); err != nil {
		return nil, err
	}
	var left atomic.Int64
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, j := range l {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := t.keeper.TakeIn(ctx, j.Ino); err != nil {
				left.Add(1)
				t.log.Warn("a copy of the metadata will lack a file's last changes", "file", j.Ino, "error", err)
			}
		})
	}
	wg.Wait()
	return &wire.Settled{At: t.m.state.Applied().Index, Left: int(left.Load())}, ctx.Err()
}

// journals is this term's keeper of files' journals.
func (t *term) newKeeper() *journal.Keeper {
	return &journal.Keeper{State: t.m.state, Servers: journalServers{t}, Log: t.log, Choose: t.journalPlace, Do: t.m.own, Client: t.m.client,
		Gone: func(id string) bool {
			p, err := t.places()
			return err == nil && (p.servers[id] == nil || p.servers[id].where == gone)
		},
		Leave: func(id string) bool {
			p, err := t.places()
			return err == nil && (p.servers[id] == nil || p.servers[id].where == gone || p.servers[id].Draining)
		}}
}

// client changes files as any other would, for what is in journals. It is made
// when it is needed first.
func (m *Master) client() *client.Client {
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	if m.own1 == nil {
		m.own1 = client.New(client.Config{Cluster: wire.NewRemote(m.cfg.Caller, m.cfg.Directory), Gateway: "master-" + m.cfg.ID, Kind: "master", Logger: m.log, Patience: 10 * time.Second, CacheBytes: 16 << 20})
	}
	return m.own1
}

// journalPlace chooses as for a chunk. A server has all of a journal or nothing,
// so with fewer servers than copies there can't be one.
func (t *term) journalPlace(_ context.Context, bucket uint32) ([]string, error) {
	var h meta.Hash
	rand.Read(h[:])
	a, err := t.allocate(&meta.QAllocate{Bucket: bucket, Chunks: []meta.Want{{Hash: h, Size: 1}}})
	if err != nil {
		return nil, err
	}
	p, err := t.places()
	if err != nil {
		return nil, err
	}
	var l, machines []string
	for _, x := range a.Items[0].Servers {
		if s := p.servers[x.ID]; s != nil && !slices.Contains(machines, s.Machine) {
			l, machines = append(l, x.ID), append(machines, s.Machine)
		}
	}
	if len(l) < a.Copies || len(l) == 0 {
		return nil, &meta.Error{Code: meta.Invalid, Text: "not enough machines for a journal"}
	}
	return l, nil
}

// journalServers reaches the chunk servers.
type journalServers struct{ t *term }

func (s journalServers) ask(ctx context.Context, server string, r *wire.Journals) (*wire.JournalAnswer, error) {
	p, err := s.t.places()
	if err != nil {
		return nil, err
	}
	x := p.servers[server]
	if x == nil {
		return nil, journal.ErrUnknown // it was given up with "server-forget"
	}
	r.Epoch = s.t.epoch
	a := &wire.JournalAnswer{}
	if err := s.t.m.cfg.Caller.Call(ctx, x.Addr, "/journals", r, a); meta.CodeOf(err) == meta.NoEntry {
		return nil, journal.ErrUnknown
	} else if err != nil {
		return nil, err
	}
	return a, nil
}

func (s journalServers) Create(ctx context.Context, server string, id meta.JournalID) error {
	_, err := s.ask(ctx, server, &wire.Journals{Do: "create", ID: id})
	return err
}

func (s journalServers) Seal(ctx context.Context, server string, id meta.JournalID) (journal.State, error) {
	a, err := s.ask(ctx, server, &wire.Journals{Do: "seal", ID: id})
	if err != nil {
		return journal.State{}, err
	}
	return a.State, nil
}

func (s journalServers) Read(ctx context.Context, server string, id meta.JournalID, after uint64) ([]journal.Change, error) {
	a, err := s.ask(ctx, server, &wire.Journals{Do: "read", ID: id, After: after})
	if err != nil {
		return nil, err
	}
	return a.Changes, nil
}

func (s journalServers) Drop(ctx context.Context, server string, id meta.JournalID) error {
	_, err := s.ask(ctx, server, &wire.Journals{Do: "drop", ID: id})
	return err
}

// unknownJournals returns those that no file has.
func (m *Master) unknownJournals(ctx context.Context, l []meta.JournalID) ([]meta.JournalID, error) {
	if err := m.node.ReadBarrier(ctx); err != nil {
		return nil, m.fails(err)
	}
	err := m.state.View(func(v *meta.View) error {
		for _, j := range v.Journals() {
			l = slices.DeleteFunc(l, func(id meta.JournalID) bool { return id == j.ID })
		}
		return nil
	})
	return l, err
}
