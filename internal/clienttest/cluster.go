// Package clienttest is a whole cluster in memory, behind the client's
// interface: the real state, without a log, and chunk servers that are maps.
// It is for testing what is built on the client.
package clienttest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/journal"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/watch"
	"github.com/paularlott/sennitfs/internal/wire"
)

type Cluster struct {
	State *meta.State
	hub   atomic.Pointer[watch.Hub]
	term  atomic.Pointer[term]
	over  sync.RWMutex // held while no master answers

	mu      sync.Mutex
	index   uint64
	before  []byte                          // the last command
	chunks  map[string]map[meta.Hash][]byte // by server
	sums    map[meta.Hash]*chunkstore.Part  // all of a chunk, for the checksums of its blocks
	secrets map[string]string
	key     wire.ClusterKey // signs tokens
	// Fail, when set, is asked before each request ("command:patch",
	// "query:pieces", "put:s1", "get:s1") and again after it ("after:command:patch"),
	// when the request has been carried out but its answer can still be lost.
	Fail func(what string) error
	// Now is the clock.
	Now   func() time.Time
	Bad   []meta.Copy // reported
	Parts int         // how often part of a chunk was read
	// Spoil, when set, changes a part of a chunk on its way.
	Spoil func(from string, p *chunkstore.Part)
	// Lost, when set, says which chunk servers aren't waited for any more.
	Lost func(server string) bool
	// Room, when set, says whether there soon may be no room for chunks, and an
	// error when there is none.
	Room func() (tight bool, err error)
	Log  *slog.Logger

	dir      string
	journals map[string]*journal.Store // of the chunk servers that are up
	takes    atomic.Pointer[journal.Keeper]
	own      *client.Client // the active master's
	ownCtx   context.Context
}

// Timing used unless Init is given another.
var Timing = meta.Timing{Ticket: int64(time.Hour), Unused: int64(24 * time.Hour), Session: int64(time.Minute),
	Removed: int64(time.Hour), Build: int64(24 * time.Hour)}

func init() { meta.CheckRecent = true }

// New makes a cluster in dir with servers s1, s2... each on its own machine.
func New(dir string, servers int, chunkSize uint32) (*Cluster, error) {
	s, err := meta.Open(dir, 0, nil)
	if err != nil {
		return nil, err
	}
	c := &Cluster{State: s, chunks: map[string]map[meta.Hash][]byte{}, sums: map[meta.Hash]*chunkstore.Part{}, secrets: map[string]string{}, key: wire.NewClusterKey(), Now: time.Now,
		dir: dir, journals: map[string]*journal.Store{}}
	c.hub.Store(c.newHub())
	ctx, cancel := context.WithCancel(context.Background())
	c.term.Store(&term{ctx, cancel})
	c.takes.Store(c.newKeeper(ctx))
	s.OnChange = func(l []meta.Touched) { c.hub.Load().Publish(l) }
	cmds := []*meta.Command{meta.NewCommand("init", &meta.Init{ChunkSize: chunkSize, Timing: Timing}),
		meta.NewCommand("level", &meta.SetLevel{Level: version.Level()})}
	for n := range servers {
		id := fmt.Sprintf("s%d", n+1)
		c.chunks[id] = map[meta.Hash][]byte{}
		if err := c.openJournals(id); err != nil {
			return nil, err
		}
		cmds = append(cmds, meta.NewCommand("server-put", &meta.PutServer{Server: meta.Server{ID: id, Machine: "machine-" + id, Addr: id,
			Disks: []meta.Disk{{ID: "disk-" + id}}}}))
	}
	for _, cmd := range cmds {
		if r, err := c.Apply(cmd); err != nil || r.Err != nil {
			return nil, errors.Join(err, fail(r))
		}
	}
	return c, nil
}

func (c *Cluster) newHub() *watch.Hub {
	h := watch.NewHub(c.filler())
	h.TakeIn = func(ctx context.Context, ino uint64) error { return c.takes.Load().TakeIn(ctx, ino) }
	return h
}

// Keeper takes in journals.
func (c *Cluster) Keeper() *journal.Keeper { return c.takes.Load() }

// filler is only used on demand, unless FillAll is called: so tests see what
// that alone does.
func (c *Cluster) filler() *watch.Filler {
	return &watch.Filler{State: c.State, Do: func(ctx context.Context, op string, body any) error {
		if err := c.check("own:" + op); err != nil {
			return err
		}
		r, err := c.Apply(meta.NewCommand(op, body))
		return errors.Join(err, fail(r))
	}}
}

// FillAll goes on with cloned folders, up to a number of steps, and says whether
// there is more to do.
func (c *Cluster) FillAll(steps int) (more bool, err error) {
	for ; ; steps-- {
		var l []uint64
		if err := c.State.View(func(v *meta.View) error { l = v.Unfilled(0, 0); return nil }); err != nil || len(l) == 0 {
			return false, err
		}
		if steps == 0 {
			return true, nil
		}
		if err := c.filler().Do(context.Background(), "fill", &meta.Fill{Inos: l}); err != nil {
			return true, err
		}
	}
}

// DropTrees removes what is in folders that were removed at once, as the active
// master does, and says in how many steps.
func (c *Cluster) DropTrees(ctx context.Context) (steps int, err error) {
	for ; ; steps++ {
		left, fill := false, []uint64(nil)
		if err := c.State.View(func(v *meta.View) error { left, fill = v.TreesLeft(); return nil }); err != nil || !left {
			return steps, err
		}
		if len(fill) > 0 {
			if err := c.filler().Do(ctx, "fill", &meta.Fill{Inos: fill}); err != nil {
				return steps, err
			}
		}
		cmd := meta.NewCommand("trees-drop", &meta.DropTrees{})
		r, err := c.hub.Load().Command(ctx, 0, cmd, c.State, func() (*meta.Reply, error) { return c.Apply(cmd) })
		if err = errors.Join(err, fail(r)); err != nil {
			return steps, err
		}
	}
}

func fail(r *meta.Reply) error {
	if r == nil || r.Err == nil {
		return nil
	}
	return r.Err
}

// Client returns a client of the cluster, as one gateway.
func (c *Cluster) Client(gateway string) *client.Client {
	return client.New(client.Config{Cluster: c, Gateway: gateway, Kind: "test", Patience: 5 * time.Second})
}

// Apply makes a change directly, as the active master would.
func (c *Cluster) Apply(cmd *meta.Command) (*meta.Reply, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	x := *cmd
	x.Rely, x.Watcher = nil, 0
	x.Now = c.Now().UnixNano()
	es := []mlog.Entry{{Index: c.index + 1, Epoch: 1, Data: meta.Encode(&x)}}
	// As a master does while the others are sent it, or were to be sent another
	// one that didn't count in the end.
	switch mrand.IntN(3) {
	case 0:
		if err := c.State.WorkAhead(es); err != nil {
			return nil, err
		}
	case 1:
		if c.before != nil {
			if err := c.State.WorkAhead([]mlog.Entry{{Index: c.index + 1, Epoch: 0, Data: c.before}}); err != nil {
				return nil, err
			}
		}
	}
	c.before = es[0].Data
	res, err := c.State.Apply(es)
	if err != nil {
		return nil, err
	}
	c.index++
	return res[0].(*meta.Reply), nil
}

func (c *Cluster) check(what string) error {
	if c.Fail != nil {
		return c.Fail(what)
	}
	return nil
}

// checkGet is check for a read. Like one over the network it ends with ctx, also
// when the server hangs.
func (c *Cluster) checkGet(ctx context.Context, server string) error {
	if c.Fail == nil {
		return nil
	}
	got := make(chan error, 1)
	go func() { got <- c.Fail("get:" + server) }()
	select {
	case err := <-got:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Cluster) Command(ctx context.Context, cmd *meta.Command) (*meta.Reply, error) {
	if err := c.check("command:" + cmd.Op); err != nil {
		return nil, err
	}
	c.over.RLock()
	defer c.over.RUnlock()
	return c.command(ctx, cmd)
}

func (c *Cluster) command(ctx context.Context, cmd *meta.Command) (*meta.Reply, error) {
	ctx, end := c.during(ctx)
	defer end()
	who := cmd.Watcher
	if cmd.Hold != 0 {
		x := *cmd // this one may be sent again
		cmd = &x
	}
	if n := new(meta.NewUser); cmd.Op == "user-new" && meta.Decode(cmd.Body, n) == nil && n.Was != "" {
		p, err := c.State.NewPassword(ctx, n)
		if err != nil {
			return nil, err
		}
		x := *cmd
		x.Op, x.Body = "user-put", meta.Encode(p)
		cmd = &x
	} else if cmd.Op == "user-new" {
		var n meta.NewUser
		if err := meta.Decode(cmd.Body, &n); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if n.Secret == "" {
			n.Secret = c.secrets[n.User.Key]
		}
		c.secrets[n.User.Key] = n.Secret
		c.mu.Unlock()
		n.User.Secret, n.User.Password, n.User.APIToken = []byte("encrypted"), nil, n.APIToken
		if err := c.State.View(func(v *meta.View) error {
			if u, ok := v.User(n.User.Key); ok {
				if n.User.Password = u.Password; n.APIToken == nil {
					n.User.APIToken = u.APIToken
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if n.Password != "" {
			var err error
			if n.User.Password, err = meta.HashPassword(n.Password); err != nil {
				return nil, err
			}
		}
		x := *cmd
		x.Op, x.Body = "user-put", meta.Encode(&meta.PutUser{User: n.User})
		cmd = &x
	} else if cmd.Op == "token-new" {
		var n meta.NewToken
		if err := meta.Decode(cmd.Body, &n); err != nil {
			return nil, err
		}
		k, err := c.State.TokenKey(n.User)
		if err != nil {
			return nil, err
		}
		k.ID = wire.KeyID(n.Public)
		p := &meta.PutKey{Key: k}
		var roles []wire.Role
		for _, r := range p.Key.Roles {
			roles = append(roles, wire.Role(r))
		}
		if p.Made, err = (wire.Ring{c.key}).Sign(n.Public, p.Key.Name, roles); err != nil {
			return nil, err
		}
		x := *cmd
		x.Op, x.Body = "key-put", meta.Encode(p)
		cmd = &x
	} else if !meta.FromClients(cmd.Op) {
		return nil, &meta.Error{Code: meta.Denied, Text: cmd.Op}
	}
	done := func(*meta.Reply) {}
	if cmd.Op == "journal-open" {
		x, fn, err := c.takes.Load().Prepare(ctx, cmd)
		if err != nil {
			return nil, err
		}
		cmd, done = x, fn
	}
	if y := cmd.Rely; y != nil {
		var missing []meta.Hash
		if err := c.State.View(func(v *meta.View) error {
			b, ok := v.BucketByID(y.Bucket)
			if !ok {
				return &meta.Error{Code: meta.NoBucket}
			}
			for _, h := range y.Hashes {
				if ch, ok := v.Chunk(h); !ok || len(ch.Copies) < b.Copies {
					missing = append(missing, h)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if len(missing) > 0 {
			return nil, &meta.Error{Code: meta.NeedChunks, Chunks: missing}
		}
	}
	r, err := c.hub.Load().Command(ctx, who, cmd, c.State, func() (*meta.Reply, error) {
		if err := c.check("apply:" + cmd.Op); err != nil {
			return nil, err
		}
		return c.Apply(cmd)
	})
	done(r)
	if err != nil {
		return nil, err
	}
	if err := c.check("after:command:" + cmd.Op); err != nil {
		return nil, err
	}
	return r, nil
}

func (c *Cluster) Query(ctx context.Context, q *meta.Query) (*meta.Answer, error) {
	c.over.RLock()
	defer c.over.RUnlock()
	return c.query(ctx, q)
}

func (c *Cluster) query(ctx context.Context, q *meta.Query) (*meta.Answer, error) {
	name, body := q.Name, q.Body
	ctx, end := c.during(ctx)
	defer end()
	if err := c.check("query:" + name); err != nil {
		return nil, err
	}
	switch name {
	case "allocate":
		var q meta.QAllocate
		if err := meta.Decode(body, &q); err != nil {
			return nil, err
		}
		b, err := c.allocate(&q)
		return &meta.Answer{Body: b}, err
	case "signing-key":
		var q meta.QSigningKey
		if err := meta.Decode(body, &q); err != nil {
			return nil, err
		}
		var u *meta.User
		var ok bool
		if err := c.State.View(func(v *meta.View) error { u, ok = v.User(q.AccessKey); return nil }); err != nil {
			return nil, err
		}
		if !ok {
			return nil, &meta.Error{Code: meta.NoEntry, Text: "user"}
		}
		c.mu.Lock()
		k := []byte("AWS4" + c.secrets[q.AccessKey])
		c.mu.Unlock()
		for _, s := range []string{q.Date, q.Region, q.Service, "aws4_request"} {
			h := hmac.New(sha256.New, k)
			io.WriteString(h, s)
			k = h.Sum(nil)
		}
		u.Hide()
		return &meta.Answer{Body: meta.Encode(&meta.SigningKey{Key: k, User: *u})}, nil
	case "login":
		var q meta.QLogin
		if err := meta.Decode(body, &q); err != nil {
			return nil, err
		}
		u, _, err := c.State.Login(ctx, &q)
		if err != nil {
			return nil, err
		}
		return &meta.Answer{Body: meta.Encode(u)}, nil
	case "status":
		st := &meta.Status{Masters: []meta.MasterStatus{{ID: "m1", Mode: "active", Epoch: 1, Reachable: true}}}
		err := c.State.View(func(v *meta.View) error {
			st.Info = v.Info()
			for _, s := range v.Servers() {
				st.Servers = append(st.Servers, meta.ServerStatus{Server: *s, Up: true,
					DiskStats: []meta.DiskStatus{{ID: s.Disks[0].ID, Path: "/data", Total: 500e9, Free: 400e9, Used: 100e9, Chunks: 1000, Up: true}}})
			}
			return nil
		})
		return &meta.Answer{Body: meta.Encode(st)}, err
	}
	if err := c.hub.Load().Tested(ctx, q, c.State); err != nil {
		return nil, err
	}
	a, err := c.hub.Load().Query(ctx, q.Watcher, func(saw func(uint64)) (*meta.Answer, error) { return c.State.ReadQuery(q, saw, nil) })
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, &meta.Error{Code: meta.Invalid, Text: "unknown query " + name}
	}
	return a, c.check("after:query:" + name)
}

func (c *Cluster) Watch(ctx context.Context, w *meta.Watch) (*meta.Watched, error) {
	if err := c.check("watch"); err != nil {
		return nil, err
	}
	return c.hub.Load().Poll(ctx, w, func(context.Context) error { return nil })
}

// Heard returns once all clients know of all changes, as they do a moment after
// those were made.
func (c *Cluster) Heard() {
	for end := time.Now().Add(5 * time.Second); c.hub.Load().Behind() > 0 && time.Now().Before(end); {
		time.Sleep(20 * time.Microsecond)
	}
}

// Close ends the cluster once no request is being answered. Later ones wait
// for ever.
func (c *Cluster) Close() {
	c.term.Load().end()
	c.over.Lock()
	for s := range c.chunks {
		c.Stop(s)
	}
	c.State.Close()
}

type term struct {
	ctx context.Context
	end context.CancelFunc
}

// during is ctx, and over when the master is.
func (c *Cluster) during(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.term.Load().ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

// NewMaster is as if another master took over: it knows of no leases, and waits
// until all that may have been given are over.
//
// Requests that wait at the old one end, without saying what became of them.
func (c *Cluster) NewMaster() {
	ctx, cancel := context.WithCancel(context.Background())
	(*c.term.Swap(&term{ctx, cancel})).end()
	c.over.Lock()
	defer c.over.Unlock()
	c.takes.Store(c.newKeeper(ctx))
	c.hub.Store(c.newHub())
	time.Sleep(watch.Over)
}

func (c *Cluster) allocate(q *meta.QAllocate) ([]byte, error) {
	a := &meta.Allocation{Ticket: c.Now().UnixNano()}
	if c.Room != nil {
		var err error
		if a.Tight, err = c.Room(); err != nil && len(q.Chunks) > 0 {
			return nil, err
		}
	}
	err := c.State.View(func(v *meta.View) error {
		b, ok := v.BucketByID(q.Bucket)
		if !ok {
			return &meta.Error{Code: meta.NoBucket}
		}
		a.Copies = b.Writes()
		for _, s := range v.Servers() {
			a.Servers = append(a.Servers, meta.Taker{Address: meta.Address{ID: s.ID, Addr: s.Addr}, Machine: s.Machine, Free: 1e9})
		}
		for _, w := range q.Chunks {
			var have []string
			for _, x := range w.Have {
				have = append(have, x.Server)
			}
			if ch, ok := v.Chunk(w.Hash); ok && !w.Force {
				for _, x := range ch.Copies {
					if !slices.Contains(have, x.Server) {
						have = append(have, x.Server)
					}
				}
			}
			var p meta.Placing
			for _, avoid := range [][]string{w.Avoid, nil} { // one that just failed is better than none
				for _, s := range v.Servers() {
					to := meta.Address{ID: s.ID, Addr: s.Addr}
					if len(have)+len(p.Servers) < b.Writes() && !slices.Contains(have, s.ID) && !slices.Contains(avoid, s.ID) && !slices.Contains(p.Servers, to) {
						p.Servers = append(p.Servers, to)
					}
				}
			}
			if len(have)+len(p.Servers) < b.Writes() {
				return &meta.Error{Code: meta.Unavailable, Text: "not enough servers"}
			}
			a.Items = append(a.Items, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return meta.Encode(a), nil
}

func (c *Cluster) Elsewhere() {}

func (c *Cluster) PassChunk(ctx context.Context, to []meta.Address, h meta.Hash, data, packed []byte) (l []meta.Receipt, err error) {
	for n, a := range to {
		if n > 0 {
			if err := c.check("pass:" + a.ID); err != nil {
				return l, err
			}
		}
		rc, err := c.PutChunk(ctx, a, h, data, packed)
		if err != nil {
			return l, err
		}
		l = append(l, rc)
	}
	return l, nil
}

func (c *Cluster) PutChunk(ctx context.Context, to meta.Address, h meta.Hash, data, packed []byte) (meta.Receipt, error) {
	if err := c.check("put:" + to.ID); err != nil {
		return meta.Receipt{}, err
	}
	if chunkstore.Sum(data) != h {
		return meta.Receipt{}, errors.New("content doesn't match its hash")
	}
	if packed != nil {
		if b, err := chunkstore.Unpack(packed); err != nil || !bytes.Equal(b, data) {
			return meta.Receipt{}, errors.New("what is compressed isn't the content")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.chunks[to.ID][h] = slices.Clone(data)
	cp := meta.Copy{Server: to.ID, Disk: "disk-" + to.ID}
	rand.Read(cp.Stamp[:])
	return meta.Receipt{Hash: h, Copy: cp, Size: uint32(len(data))}, nil
}

func (c *Cluster) GetChunk(ctx context.Context, from meta.Address, h meta.Hash) ([]byte, error) {
	if err := c.checkGet(ctx, from.ID); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.chunks[from.ID][h]
	if !ok {
		return nil, chunkstore.ErrNotFound
	}
	if chunkstore.Sum(b) != h {
		return nil, chunkstore.ErrCorrupt
	}
	return slices.Clone(b), nil
}

func (c *Cluster) GetPart(ctx context.Context, from meta.Address, h meta.Hash, off, n int) (*chunkstore.Part, error) {
	if err := c.checkGet(ctx, from.ID); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.chunks[from.ID][h]
	if !ok {
		return nil, chunkstore.ErrNotFound
	}
	c.Parts++
	first, end := chunkstore.Blocks(off, n, len(b))
	if first >= end {
		return nil, chunkstore.ErrRange
	}
	all := c.sums[h] // as a chunk server has them in memory
	if all == nil {
		all = chunkstore.PartOf(h, b, 0, len(b))
		c.sums[h] = all
	}
	const bs = chunkstore.BlockSize
	p := &chunkstore.Part{Off: first, Size: len(b), Data: slices.Clone(b[first:end]), Sums: slices.Clone(all.Sums[first/bs : (end+bs-1)/bs])}
	if c.Spoil != nil {
		c.Spoil(from.ID, p)
	}
	if !p.Good(h) { // as wire.Remote does
		return nil, chunkstore.ErrCorrupt
	}
	return p, nil
}

func (c *Cluster) ReportBad(h meta.Hash, cp meta.Copy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Bad = append(c.Bad, cp)
}

// Stored is how many chunks a server holds.
func (c *Cluster) Stored(server string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.chunks[server])
}

// Check returns the contradictions in the state, none if all is well.
func (c *Cluster) Check() (problems []string) {
	if err := c.State.View(func(v *meta.View) error { problems = v.Check(); return nil }); err != nil {
		problems = append(problems, err.Error())
	}
	return problems
}
