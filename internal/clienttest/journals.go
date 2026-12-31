package clienttest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/journal"
	"github.com/paularlott/sennitfs/internal/meta"
)

// newKeeper takes journals in as the active master does. Its background work
// isn't done, unless a test calls Run.
func (c *Cluster) newKeeper(ctx context.Context) *journal.Keeper {
	return &journal.Keeper{State: c.State, Servers: (*journalServers)(c), Log: c.log(),
		Choose: func(_ context.Context, bucket uint32) (l []string, err error) {
			err = c.State.View(func(v *meta.View) error {
				b, ok := v.BucketByID(bucket)
				if !ok {
					return &meta.Error{Code: meta.NoBucket}
				}
				for _, s := range v.Servers() {
					if !c.Down(s.ID) && len(l) < b.Writes() {
						l = append(l, s.ID)
					}
				}
				if len(l) < b.Writes() {
					return &meta.Error{Code: meta.Unavailable, Text: "not enough servers"}
				}
				return nil
			})
			return l, err
		},
		Do: func(_ context.Context, op string, body, out any) error {
			if err := errors.Join(c.check("own:"+op), ctx.Err()); err != nil {
				return err
			}
			r, err := c.Apply(meta.NewCommand(op, body))
			if err = errors.Join(err, fail(r)); err != nil || out == nil {
				return err
			}
			return meta.Decode(r.Body, out)
		},
		Client: func() *client.Client { return c.keeperClient(ctx) },
		Gone:   func(id string) bool { return c.Lost != nil && c.Lost(id) },
		Leave:  func(id string) bool { return c.Lost != nil && c.Lost(id) }}
}

func (c *Cluster) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.New(slog.DiscardHandler)
}

// keeperClient is another for each master, which ends when that one does.
func (c *Cluster) keeperClient(ctx context.Context) *client.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.own == nil || c.ownCtx != ctx {
		c.own, c.ownCtx = client.New(client.Config{Cluster: &asMaster{c, ctx}, Gateway: fmt.Sprintf("master-%d", c.index), Kind: "master", Patience: 5 * time.Second}), ctx
		own := c.own
		context.AfterFunc(ctx, func() { own.Close() })
	}
	return c.own
}

// asMaster is the cluster for the active master itself. A request of its own is
// made while others wait at it for that.
type asMaster struct {
	*Cluster
	ctx context.Context
}

func (c *asMaster) Command(ctx context.Context, cmd *meta.Command) (*meta.Reply, error) {
	if c.ctx.Err() != nil {
		return nil, c.ctx.Err()
	}
	return c.command(ctx, cmd)
}

func (c *asMaster) Query(ctx context.Context, q *meta.Query) (*meta.Answer, error) {
	if c.ctx.Err() != nil {
		return nil, c.ctx.Err()
	}
	return c.query(ctx, q)
}

func (c *Cluster) openJournals(server string) error {
	s, err := journal.Open(c.Journals(server), 0)
	if err == nil {
		c.journals[server] = s
	}
	return err
}

// Journals is the folder a chunk server has them in.
func (c *Cluster) Journals(server string) string { return filepath.Join(c.dir, "journals", server) }

// Down says whether a chunk server's journals can't be reached.
func (c *Cluster) Down(server string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.journals[server] == nil
}

// Stop has a chunk server's journals not answer until Start. It keeps them.
func (c *Cluster) Stop(server string) {
	c.mu.Lock()
	j := c.journals[server]
	delete(c.journals, server)
	c.mu.Unlock()
	if j != nil {
		j.Close()
	}
}

func (c *Cluster) Start(server string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journals[server] != nil {
		return nil
	}
	return c.openJournals(server)
}

// Wipe loses a stopped chunk server's journals.
func (c *Cluster) Wipe(server string) error {
	return os.RemoveAll(c.Journals(server))
}

func (c *Cluster) store(server string) (*journal.Store, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if j := c.journals[server]; j != nil {
		return j, nil
	}
	return nil, &meta.Error{Code: meta.Unavailable, Text: server + " is down"}
}

func (c *Cluster) with(server, what string, fn func(*journal.Store) error) error {
	if err := c.check(what + ":" + server); err != nil {
		return err
	}
	j, err := c.store(server)
	if err != nil {
		return err
	}
	if err := fn(j); err != nil {
		return err
	}
	return c.check("after:" + what + ":" + server)
}

// AddJournal is for clients: see client.Cluster.
func (c *Cluster) AddJournal(ctx context.Context, to meta.Address, id meta.JournalID, n, upto uint64, body []byte) error {
	return c.with(to.ID, "journal", func(j *journal.Store) error { return j.Add(id, n, upto, body) })
}

type journalServers Cluster

func (s *journalServers) Create(_ context.Context, server string, id meta.JournalID) error {
	return (*Cluster)(s).with(server, "journal-create", func(j *journal.Store) error { return j.Create(id) })
}

func (s *journalServers) Seal(_ context.Context, server string, id meta.JournalID) (st journal.State, err error) {
	err = (*Cluster)(s).with(server, "journal-seal", func(j *journal.Store) (err error) { st, err = j.Seal(id); return err })
	return st, err
}

func (s *journalServers) Read(_ context.Context, server string, id meta.JournalID, after uint64) (l []journal.Change, err error) {
	err = (*Cluster)(s).with(server, "journal-read", func(j *journal.Store) (err error) { l, err = j.Read(id, after, journal.ReadSize); return err })
	return l, err
}

func (s *journalServers) Drop(_ context.Context, server string, id meta.JournalID) error {
	return (*Cluster)(s).with(server, "journal-drop", func(j *journal.Store) error { return j.Drop(id) })
}

// End ends a session, as the active master does when it isn't renewed.
func (c *Cluster) End(session uint64) error {
	c.over.RLock()
	defer c.over.RUnlock()
	cmd := meta.NewCommand("session-end", &meta.EndSession{ID: session})
	r, err := c.hub.Load().Command(context.Background(), 0, cmd, c.State, func() (*meta.Reply, error) { return c.Apply(cmd) })
	return errors.Join(err, fail(r))
}
