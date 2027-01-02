// Package master is the service around the metadata log: it takes requests,
// becomes active when chosen, and while active looks after chunk servers,
// repair, deletion and sessions.
package master

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/alert"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/logstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/room"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/wire"
)

type Config struct {
	ID   string
	Addr string // where the others reach it
	// Masters are the configured ones: see mlog.Config.
	Masters   []wire.Peer
	Directory *wire.Directory // is told who the masters are
	Dir       string
	// FlushEvery is how often the log is flushed, 0 for before each answer.
	FlushEvery time.Duration
	Cache      int64 // bytes, for reading the state
	Keys       wire.Ring
	Caller     *wire.Caller
	// Second is its address on the storage network, if it is on one. The Caller
	// then goes over Routes, which are told who else is.
	Second string
	Routes *wire.Routes
	Logger *slog.Logger
	// Recover starts this master as one whose data may be old, whatever it
	// looks like: for a disk restored from a copy.
	Recover bool
	// TrustData is the opposite: see mlog.Config.
	TrustData bool

	Init   meta.Init // for a new cluster. Its times are for any
	Timing Timing
	Alerts alert.Config
}

// Timing of what the active master does by itself.
type Timing struct {
	Up           time.Duration // a chunk server heard from within this is up (8s)
	DownWait     time.Duration // before repairing for one that is missing (5m)
	DeleteWait   time.Duration // between condemning a copy and deleting it (10m)
	LeftoverWait time.Duration // before condemning a copy nobody knows of (24h)
	ScanEvery    time.Duration // looking through all chunks, when nothing happened (10m)
	RepairRate   int64         // bytes a second in all (100 MB/s)
	Repairs      int           // at once (8)
	LateCopies   int           // made at once of what was just written (32)
	RescueWait   time.Duration // before condemning what a rescued cluster doesn't know (30 days)
	Withdraw     time.Duration // not standing for election after failing (15s)
	// NoBalance leaves disks as uneven as they get. Draining still moves.
	NoBalance      bool
	BalancePercent int   // a disk this far from the average starts moving (5)
	BalanceRate    int64 // bytes a second to move with (50 MB/s)
}

func (t *Timing) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&t.Up, 8*time.Second)
	def(&t.DownWait, 5*time.Minute)
	def(&t.DeleteWait, 10*time.Minute)
	def(&t.LeftoverWait, 24*time.Hour)
	def(&t.RescueWait, 30*24*time.Hour)
	def(&t.ScanEvery, 10*time.Minute)
	def(&t.Withdraw, 15*time.Second)
	if t.BalancePercent <= 0 {
		t.BalancePercent = 5
	}
	if t.BalanceRate <= 0 {
		t.BalanceRate = 50e6
	}
	if t.RepairRate <= 0 {
		t.RepairRate = 100e6
	}
	if t.Repairs <= 0 {
		t.Repairs = 8
	}
	if t.LateCopies <= 0 {
		t.LateCopies = 32
	}
}

// Election is gossip's part: see package members.
type Election interface {
	Stand(yes bool)
	Chosen() bool
	Leader() string
	OnChange(func())
	List() []meta.MemberStatus
	// Size says how many masters there are, and Forget that one isn't any more.
	Size(int)
	Forget(name string)
}

type Master struct {
	cfg   Config
	log   *slog.Logger
	store *logstore.Store

	receiptMu   sync.RWMutex
	receiptKeys map[string][][]byte // by chunk server, as in the ring
	state       *meta.State
	node        *mlog.Node
	elect       Election
	secrets     secrets

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	poke   chan struct{}
	leave  chan chan error // asks lead to hand over: see pass.go
	gate   gate
	guests guests
	heir   atomic.Pointer[passed]

	term  atomic.Pointer[term] // while active
	away  atomic.Int64         // until when not to stand for election, in Unix nanoseconds
	told  mlog.Stated          // the set that others were told of last
	peers peers

	alerts alerts

	instance         string
	started          time.Time
	queries, changes atomic.Uint64

	clientMu sync.Mutex
	own1     *client.Client // see client
}

// reserved is for going on, with all but what can be left, when something else
// has filled the disk. Elections and deleting take little.
const reserved = 32 << 20

// New opens the data. The master takes part once Start is called, and answers
// others from when Register was.
func New(cfg Config) (*Master, error) {
	cfg.Timing.defaults()
	cfg.Alerts.Fill()
	if err := os.MkdirAll(cfg.Dir, 0700); err != nil {
		return nil, err
	}
	var founders []mlog.Member // if this is a new cluster
	for _, p := range cfg.Masters {
		founders = append(founders, mlog.Member{ID: p.ID, Addr: p.Addr})
	}
	m := &Master{cfg: cfg, log: cfg.Logger.With("master", cfg.ID), poke: make(chan struct{}, 1), leave: make(chan chan error), instance: rand.Text(), started: time.Now()}
	var err error
	if m.secrets, err = newSecrets(cfg.Keys); err != nil {
		return nil, err
	}
	reserve, start := room.NewReserve(cfg.Dir, "reserve", reserved), room.NewReserve(cfg.Dir, "reserve-start", 4<<20)
	if free, err := room.Free(cfg.Dir); err == nil && free < 1<<20 && !start.Release() {
		reserve.Release()
	}
	if m.store, err = logstore.Open(filepath.Join(cfg.Dir, "log"), logstore.Options{Every: cfg.FlushEvery, Logger: m.log, Reserve: reserve}); err != nil {
		return nil, fmt.Errorf("opening the log: %w", err)
	}
	if cfg.Recover {
		hs, exists, err := m.store.Load()
		if err == nil && exists && !hs.Recovering {
			hs.Recovering = true
			err = m.store.SaveHard(hs)
		}
		if err != nil {
			m.store.Close()
			return nil, err
		}
	}
	if m.state, err = meta.OpenWith(filepath.Join(cfg.Dir, "state"), cfg.Cache, reserve, m.log); err != nil {
		m.store.Close()
		return nil, fmt.Errorf("opening the state: %w", err)
	}
	m.state.OnChange = func(l []meta.Touched) {
		if t := m.term.Load(); t != nil {
			t.hub.Publish(l)
		}
	}
	m.state.OnShort = func(l []meta.Short) {
		if t := m.term.Load(); t != nil {
			t.short(l)
		}
	}
	m.node, err = mlog.New(mlog.Config{ID: cfg.ID, Addr: cfg.Addr, Founders: founders, Storage: m.store, State: m.state,
		Transport: wire.NewLogTransport(cfg.Caller), Logger: m.log, TrustData: cfg.TrustData})
	if err != nil {
		m.state.Close()
		m.store.Close()
		return nil, err
	}
	if err := start.Refill(); err != nil && !room.Lacks(err) {
		m.log.Warn("making the reserve for starting", "error", err)
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.readBook()
	return m, nil
}

func (m *Master) Start(e Election) {
	m.elect = e
	e.OnChange(func() {
		select {
		case m.poke <- struct{}{}:
		default:
		}
	})
	m.node.Start()
	m.wg.Go(m.lead)
	m.wg.Go(m.watchPeers)
}

func (m *Master) Close() {
	m.cancel()
	m.wg.Wait()
	m.clientMu.Lock()
	if m.own1 != nil {
		m.own1.Close()
	}
	m.clientMu.Unlock()
	m.node.Stop()
	m.state.Close()
	m.store.Close()
}

// Node is for tests and status.
func (m *Master) Node() *mlog.Node { return m.node }

// State is for tests.
func (m *Master) State() *meta.State { return m.state }

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// giveUp is how long a chosen master may fail to work before it lets another
// be chosen.
const giveUp = 10 * time.Second

// lead follows the election's advice. Nothing here is needed for safety.
func (m *Master) lead() {
	var chosen time.Time // since when, without managing
	for {
		select {
		case <-m.poke:
		case done := <-m.leave:
			done <- m.pass()
		case <-time.After(200 * time.Millisecond):
		case <-m.ctx.Done():
			m.stopTerm()
			return
		}
		now := time.Now()
		alone := m.tell()
		stand := m.node.CanLead() && now.UnixNano() > m.away.Load()
		m.elect.Stand(stand)
		epoch, active := m.node.Active()
		if t := m.term.Load(); t != nil && (!active || t.epoch != epoch) {
			m.stopTerm()
		}
		switch {
		case active && m.node.Stalled() > giveUp:
			m.log.Warn("no majority of masters answers, giving way", "epoch", epoch)
			m.node.Deactivate()
			m.stopTerm()
			m.withdraw()
			chosen = time.Time{}
		case active:
			// Also when no longer chosen: it goes on until another takes over.
			chosen = time.Time{}
			if m.term.Load() == nil {
				m.startTerm(epoch)
			}
		case !stand || !m.elect.Chosen() && !alone || m.node.Follows(time.Second):
			// When the masters change, others may be chosen while the active one is
			// well. It goes on, and this one takes over when it falls silent.
			chosen = time.Time{}
		default:
			if chosen.IsZero() {
				chosen = now
			}
			err := m.node.Activate(m.ctx)
			if err == nil {
				select {
				case m.poke <- struct{}{}:
				default:
				}
				continue
			}
			if time.Since(chosen) > giveUp {
				m.log.Warn("chosen but can't take over, giving way", "error", err)
				m.withdraw()
				chosen = time.Time{}
			}
			sleep(m.ctx, 100*time.Millisecond)
		}
	}
}

func (m *Master) notActive() error {
	l := m.node.Leader()
	if l == "" || l == m.cfg.ID {
		l = m.elect.Leader()
	}
	return &meta.Error{Code: meta.NotActive, Text: l}
}

// fails turns the log's errors into ones for clients. Only NotActive says that
// nothing was done.
func (m *Master) fails(err error) error {
	if errors.Is(err, mlog.ErrNotActive) || errors.Is(err, mlog.ErrNoRoom) {
		return m.notActive()
	}
	return &meta.Error{Code: meta.Unavailable, Text: err.Error()}
}

// do adds a command to the log and returns its result.
func (m *Master) do(ctx context.Context, c *meta.Command) (*meta.Reply, error) {
	c.Now = time.Now().UnixNano()
	r, err := m.node.Propose(ctx, meta.Encode(c))
	if err != nil {
		return nil, m.fails(err)
	}
	return r.(*meta.Reply), nil
}

// own is do for the master's own commands.
func (m *Master) own(ctx context.Context, op string, body, out any) error {
	r, err := m.do(ctx, meta.NewCommand(op, body))
	if err != nil {
		return err
	}
	if r.Err != nil {
		return r.Err
	}
	if out != nil {
		return meta.Decode(r.Body, out)
	}
	return nil
}

// Register adds the requests masters answer to mux.
func (m *Master) Register(mux *http.ServeMux) {
	wire.ServeLog(mux, func() *mlog.Node { return m.node }, m.state)
	outer := mux
	mux = http.NewServeMux()
	outer.Handle("/master/", wire.OfCluster(func() string { s, _ := m.node.Masters(); return s.Set.Cluster }, mux))
	wire.Handle(mux, "/master/masters", func(context.Context, *struct{}) (any, error) {
		l := m.masters()
		l.Second = m.storage()
		return l, nil
	})
	wire.Handle(mux, "/master/change", func(ctx context.Context, c *wire.ChangeMasters) (any, error) { return m.change(ctx, c) })
	wire.Handle(mux, "/master/command", func(ctx context.Context, c *meta.Command) (any, error) { return m.command(ctx, c) })
	wire.Handle(mux, "/master/query", func(ctx context.Context, q *meta.Query) (any, error) { return m.query(ctx, q) })
	wire.Handle(mux, "/master/watch", func(ctx context.Context, w *meta.Watch) (any, error) { return m.watch(ctx, w) })
	wire.Handle(mux, "/master/takeover", func(ctx context.Context, p *passed) (any, error) { return nil, m.takeOver(ctx, p) })
	wire.Handle(mux, "/master/ping", func(context.Context, *struct{}) (any, error) {
		s := m.node.Status()
		s.Version, s.Keys, s.Second = version.Version, m.cfg.Keys.IDs(), m.cfg.Second
		return s, nil
	})
	wire.Handle(mux, "/master/renew", func(ctx context.Context, q *wire.Renew) (any, error) { return m.renew(ctx, q) })
	wire.Handle(mux, "/master/alerts", func(_ context.Context, q *wire.AlertBook) (any, error) { return m.takeBook(q) })
	wire.Handle(mux, "/master/alert-test", func(ctx context.Context, _ *struct{}) (any, error) { return m.testAlerts(ctx), nil })
	wire.Handle(mux, "/master/check", func(context.Context, *struct{}) (any, error) {
		c := &wire.Checked{}
		at, sum, err := m.state.Digest()
		if err != nil {
			return nil, err
		}
		c.Index, c.Sum = at.Index, sum
		return c, m.state.View(func(v *meta.View) error { c.Problems = v.Check(); return nil })
	})
	mux.HandleFunc("GET /master/copy", m.serveCopy)
	wire.Handle(mux, "/master/settle", func(ctx context.Context, _ *struct{}) (any, error) {
		t, err := m.willing(ctx)
		if err != nil {
			return nil, err
		}
		return t.takeAll(ctx)
	})
	wire.Handle(mux, "/master/damaged", func(ctx context.Context, q *wire.QDamaged) (any, error) {
		t, err := m.willing(ctx)
		if err != nil {
			return nil, err
		}
		return t.damaged(q)
	})
	wire.Handle(mux, "/master/hello", func(ctx context.Context, h *wire.Hello) (any, error) {
		if err := m.gate.enter(ctx); err != nil {
			return nil, err
		}
		defer m.gate.left()
		t := m.term.Load()
		if t == nil {
			return nil, m.notActive()
		}
		// The name says which copies are its own.
		if who := wire.Who(ctx); who == nil || !who.Cluster && who.Name != h.Server.ID {
			return nil, &meta.Error{Code: meta.Denied, Text: fmt.Sprintf("%s says it is chunk server %q: the names have to be the same", who, h.Server.ID)}
		}
		draining, err := t.hello(ctx, h)
		if err != nil {
			return nil, err
		}
		w := &wire.Welcome{Epoch: t.epoch, Draining: draining}
		w.ReceiptKey, w.Now = m.agreed().Derive(meta.ReceiptPurpose(h.Server.ID)), time.Now().UnixNano()
		if k := m.state.Keys(); !bytes.Equal(k.Sum, h.KeysSum) {
			w.Keys = &wire.GoodKeys{IDs: k.IDs}
		}
		if h.Second != "" {
			w.Second = t.storage()
		}
		return w, nil
	})
	wire.Handle(mux, "/master/journals", func(ctx context.Context, l *[]meta.JournalID) (any, error) {
		if _, err := m.willing(ctx); err != nil {
			return nil, err
		}
		return m.unknownJournals(ctx, *l)
	})
	wire.Handle(mux, "/master/bad", func(ctx context.Context, b *wire.Bad) (any, error) {
		t := m.term.Load()
		if t == nil {
			return nil, m.notActive()
		}
		t.reportBad(b)
		return nil, nil
	})
}

// willing fails at once when this master can't do anything now, rather than
// keep a client waiting.
func (m *Master) willing(ctx context.Context) (*term, error) {
	t := m.term.Load()
	if t == nil || m.node.Stalled() > 3*time.Second {
		return nil, m.notActive()
	}
	// Leases that the one before gave may still be good.
	if d := time.Until(t.ready); d > 0 && !(sleep(ctx, d) && m.term.Load() == t) {
		return nil, m.notActive()
	}
	return t, nil
}

// noRoom refuses what can be left while the disks of the masters are nearly full.
// Then there is enough for all that has to go on: deleting first of all.
func noRoom() error {
	return &meta.Error{Code: meta.Full, Text: "the disks of the masters are full"}
}

// forJournals says whether a session is one of a master. They take journals into
// their files, without which those can't be read.
func (m *Master) forJournals(session uint64) (yes bool) {
	m.state.View(func(v *meta.View) error {
		s, ok := v.Session(session)
		yes = ok && s.Kind == "master"
		return nil
	})
	return yes
}

func (m *Master) command(ctx context.Context, c *meta.Command) (rep *meta.Reply, _ error) {
	if err := m.gate.enter(ctx); err != nil {
		return nil, err
	}
	defer m.gate.left()
	who := c.Watcher
	c.Watcher = 0
	t, err := m.willing(ctx)
	if err != nil {
		return nil, err
	}
	a, err := m.asker(ctx)
	if err != nil {
		return nil, err
	}
	if !t.hub.Of(who, a.ID()) {
		return nil, &meta.Error{Code: meta.Denied, Text: "that watcher is another's"}
	}
	if c, err = a.WithoutBad(c); err != nil {
		return nil, err
	}
	if err := m.state.MayCommand(a, c, &t.owners); err != nil {
		return nil, err
	}
	if meta.Grows(c.Op) && !c.Again && m.room() == mlog.None && !m.forJournals(c.Session) {
		return nil, noRoom()
	}
	c.Again = false
	m.changes.Add(1)
	may := *c // as it was asked for
	switch c.Op {
	case "session-open":
		var o meta.OpenSession
		if err := meta.Decode(c.Body, &o); err != nil {
			return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
		}
		o.Key = a.ID()
		c.Body = meta.Encode(&o)
	case "key-new":
		if c, err = m.newKey(c); err != nil {
			return nil, err
		}
	case "token-new":
		if c, err = m.newToken(c); err != nil {
			return nil, err
		}
	case "key-put":
		return nil, &meta.Error{Code: meta.Denied, Text: "use key-new"}
	case "user-new":
		if c, err = m.newUser(ctx, c); err != nil {
			return nil, err
		}
	case "user-put":
		return nil, &meta.Error{Code: meta.Denied, Text: "use user-new"}
	case "journal-give-up":
		var g meta.GiveUpJournal
		if err := meta.Decode(c.Body, &g); err != nil {
			return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
		}
		if err := t.keeper.GiveUp(ctx, g.Ino); err != nil {
			return nil, err
		}
		return &meta.Reply{}, nil
	case "journal-open":
		x, done, err := t.keeper.Prepare(ctx, c)
		if err != nil {
			return nil, err
		}
		c = x
		defer func() { done(rep) }()
	case "remove-tree":
		if t.level() < treeLevel { // masters of the version before don't know it
			return nil, &meta.Error{Code: meta.Unavailable, Text: "removing a folder at once needs version 0.11 on all masters and chunk servers"}
		}
	case "server-forget":
		var f meta.ForgetServer
		if err := meta.Decode(c.Body, &f); err != nil {
			return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
		}
		if err := t.forget(ctx, f.ID); err != nil {
			return nil, err
		}
	default:
		if !meta.FromClients(c.Op) {
			return nil, &meta.Error{Code: meta.Denied, Text: c.Op}
		}
	}
	if y := c.Rely; y != nil {
		c.Rely = nil
		if err := t.relied(y); err != nil {
			return nil, err
		}
	}
	t.wrote(c.Session, wire.Host(ctx))
	r, err := t.hub.Command(ctx, who, c, m.state, func() (*meta.Reply, error) {
		// Others may have been waited for.
		if now, err := m.asker(ctx); err != nil {
			return nil, err
		} else if now.Key != a.Key {
			if err := m.state.MayCommand(now, &may, &t.owners); err != nil {
				return nil, err
			}
		}
		return m.do(ctx, c)
	})
	if err == nil && len(r.News) > 0 {
		if r.News, err = m.state.TrimTouched(a, r.News); err != nil {
			return nil, err
		}
	}
	if err == nil && r.Err == nil && c.Op == "session-open" {
		var s meta.Session
		if meta.Decode(r.Body, &s) == nil {
			t.owners.Set(s.ID, s.Key)
			t.wrote(s.ID, wire.Host(ctx))
		}
	}
	if err == nil && r.Err == nil && (c.Op == "server-drain" || c.Op == "bucket-update" || c.Op == "server-tag" || c.Op == "maintenance") {
		t.scanSoon()
	}
	if err == nil && r.Err == nil && c.Op == "promote" {
		var p meta.Promoted
		if meta.Decode(r.Body, &p) == nil && len(p.Hashes) > 0 {
			t.place(p.Hashes...)
		}
	}
	return r, err
}

// treeLevel is the version since which there is "remove-tree".
const treeLevel = 11

// apiLevel is the version since which users have User.API.
const apiLevel = 10

// newUser encrypts the secret, so that neither the log nor the state has it.
func (m *Master) newUser(ctx context.Context, c *meta.Command) (*meta.Command, error) {
	var n meta.NewUser
	if err := meta.Decode(c.Body, &n); err != nil {
		return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
	}
	if n.Was != "" {
		p, err := m.state.NewPassword(ctx, &n)
		if err != nil {
			return nil, err
		}
		x := *c
		x.Op, x.Body = "user-put", meta.Encode(p)
		return &x, nil
	}
	// What isn't given stays as it is.
	n.User.Secret, n.User.Password, n.User.APIToken = nil, nil, nil
	if err := m.state.View(func(v *meta.View) error {
		// Masters of the version before would leave it out of what they store.
		if n.User.API && v.Info().Level < apiLevel {
			return &meta.Error{Code: meta.Unavailable, Text: "access to the API needs version 0.10 on all masters and chunk servers"}
		}
		if u, ok := v.User(n.User.Key); ok {
			n.User.Secret, n.User.Password, n.User.APIToken = u.Secret, u.Password, u.APIToken
		} else if n.Secret == "" {
			return &meta.Error{Code: meta.Invalid, Text: "a new user needs a secret"}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if n.APIToken != nil {
		n.User.APIToken = n.APIToken
	}
	if n.Password != "" {
		var err error
		if n.User.Password, err = meta.HashPassword(n.Password); err != nil {
			return nil, err
		}
	}
	if n.Secret != "" {
		n.User.Secret = m.secrets.seal(m.sealBy(), n.User.Key, n.Secret)
	}
	x := *c
	x.Op, x.Body = "user-put", meta.Encode(&meta.PutUser{User: n.User})
	return &x, nil
}

func (m *Master) query(ctx context.Context, q *meta.Query) (*meta.Answer, error) {
	if err := m.gate.enter(ctx); err != nil {
		return nil, err
	}
	defer m.gate.left()
	t, err := m.willing(ctx)
	if err != nil {
		return nil, err
	}
	a, err := m.asker(ctx)
	if err != nil {
		return nil, err
	}
	if !t.hub.Of(q.Watcher, a.ID()) {
		return nil, &meta.Error{Code: meta.Denied, Text: "that watcher is another's"}
	}
	if q.Name != "status" {
		m.queries.Add(1)
	}
	// Whether it may ask at all is known at once, and for these two that is all.
	if q.Name == "balance" || q.Name == "allocate" {
		if err := m.state.MayQuery(a, q); err != nil {
			return nil, err
		}
	}
	if q.Name == "balance" {
		var b meta.QBalance
		if err := meta.Decode(q.Body, &b); err != nil {
			return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
		}
		t.evenNow(b.On)
		return &meta.Answer{Body: meta.Encode(struct{}{})}, nil
	}
	if q.Name == "allocate" {
		// Only advice: the change that uses the copies is checked by itself.
		var b meta.QAllocate
		if err := meta.Decode(q.Body, &b); err != nil {
			return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
		}
		r, err := t.allocate(&b)
		if err != nil {
			return nil, err
		}
		return &meta.Answer{Body: meta.Encode(r)}, nil
	}
	if !q.Leased || !t.hub.Has(q.Watcher) {
		if err := m.node.ReadBarrier(ctx); err != nil {
			return nil, m.fails(err)
		}
	}
	if err := m.state.MayQuery(a, q); err != nil {
		return nil, err
	}
	switch q.Name {
	case "signing-key":
		var k meta.QSigningKey
		if err := meta.Decode(q.Body, &k); err != nil {
			return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
		}
		b, err := m.signingKey(a, &k)
		return &meta.Answer{Body: b}, err
	case "login":
		var l meta.QLogin
		if err := meta.Decode(q.Body, &l); err != nil {
			return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
		}
		u, anew, err := m.state.Login(ctx, &l)
		if err != nil {
			return nil, err
		}
		if anew != nil { // they needn't wait, and next time will do if it fails
			go func() {
				ctx, cancel := context.WithTimeout(t.ctx, 10*time.Second)
				defer cancel()
				if err := m.own(ctx, "user-put", anew, nil); err != nil {
					m.log.Warn("a password could not be hashed again with Argon2id", "user", u.Name, "error", err)
					return
				}
				m.log.Info("a user signed in, and their password is now hashed with Argon2id", "user", u.Name)
			}()
		}
		return &meta.Answer{Body: meta.Encode(u)}, nil
	case "status":
		s, err := t.status()
		if err != nil {
			return nil, err
		}
		b, err := a.Trim(q.Name, meta.Encode(s))
		return &meta.Answer{Body: b}, err
	}
	if err := t.hub.Tested(ctx, q, m.state); err != nil {
		return nil, err
	}
	r, err := t.hub.Query(ctx, q.Watcher, func(saw func(uint64)) (*meta.Answer, error) { return m.state.ReadQuery(q, saw, t.reachable) })
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, &meta.Error{Code: meta.Invalid, Text: "unknown query " + q.Name}
	}
	r.Body, err = a.Trim(q.Name, r.Body)
	return r, err
}

func (m *Master) signingKey(a *meta.Asker, q *meta.QSigningKey) ([]byte, error) {
	var u *meta.User
	if err := m.state.View(func(v *meta.View) error {
		x, ok := v.User(q.AccessKey)
		if !ok {
			return &meta.Error{Code: meta.NoEntry, Text: "user"}
		}
		if !a.MaySign(x) {
			return &meta.Error{Code: meta.NoEntry, Text: "user"} // as far as this key is concerned
		}
		u = x
		return nil
	}); err != nil {
		return nil, err
	}
	secret, _, err := m.secrets.open(u)
	if err != nil {
		return nil, err
	}
	k := append([]byte("AWS4"), secret...)
	for _, s := range []string{q.Date, q.Region, q.Service, "aws4_request"} {
		h := hmac.New(sha256.New, k)
		h.Write([]byte(s))
		k = h.Sum(nil)
	}
	u.Hide()
	return meta.Encode(&meta.SigningKey{Key: k, User: *u}), nil
}
