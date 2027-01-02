// Package client is how S3, NFS and UI servers and the command line use the
// cluster: requests go to the active master, wherever that is, and chunks go
// straight to and from chunk servers.
package client

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/timing"
)

// Cluster is the network below: one attempt at one request.
type Cluster interface {
	// Command and Query ask the master that seems to be active. An error that
	// isn't a *meta.Error says nothing about whether it was done.
	Command(ctx context.Context, c *meta.Command) (*meta.Reply, error)
	Query(ctx context.Context, q *meta.Query) (*meta.Answer, error)
	// Watch has the active master tell of changes: see package watch.
	Watch(ctx context.Context, w *meta.Watch) (*meta.Watched, error)
	// Elsewhere tells it that the last answer was no good, so the next attempt
	// looks for another master.
	Elsewhere()
	// PutChunk stores data. packed is the same compressed, or nil.
	PutChunk(ctx context.Context, to meta.Address, h meta.Hash, data, packed []byte) (meta.Receipt, error)
	// PassChunk sends it to the first of several, which passes it on to the next.
	// The receipts are of those that have it, also with an error.
	PassChunk(ctx context.Context, to []meta.Address, h meta.Hash, data, packed []byte) ([]meta.Receipt, error)
	// GetChunk returns a chunk that has been checked against its hash.
	GetChunk(ctx context.Context, from meta.Address, h meta.Hash) ([]byte, error)
	// GetPart returns the blocks of a chunk that n bytes from off on are in, checked
	// against their checksums.
	GetPart(ctx context.Context, from meta.Address, h meta.Hash, off, n int) (*chunkstore.Part, error)
	// AddJournal adds change n to a journal on a chunk server, which has to have
	// all before it. Those up to upto aren't needed there any more.
	AddJournal(ctx context.Context, to meta.Address, id meta.JournalID, n, upto uint64, body []byte) error
	// ReportBad tells the active master that a copy couldn't be read.
	ReportBad(h meta.Hash, c meta.Copy)
}

type Config struct {
	Cluster Cluster
	Gateway string // this server's own name, the same after a restart
	Kind    string // "s3", "nfs", "ui", "cli"
	Logger  *slog.Logger
	// Patience is how long a request is repeated while no master or not enough
	// chunk servers answer (30s). A context can end it sooner.
	Patience   time.Duration
	CacheBytes int64 // chunks kept in memory (128 MiB, 32 with a DiskCache)
	// DiskCache is a folder on this machine for chunks, and how much to keep there,
	// as folder=size. Others can use the same one.
	DiskCache string
	Uploads   int  // chunks uploaded at once (16)
	Plain     bool // chunks are not to be compressed
	// Remember is how many bytes of metadata to keep in memory at most, 0 for
	// none. What others change is heard of a moment after they made it.
	Remember int64
	// While there is more than RememberMin, what wasn't used for RememberAge
	// (30m) is dropped. The same goes for all content in memory.
	RememberMin int64
	RememberAge time.Duration
	// OnSessionLost is called when the session ended without Close, and with it
	// every lock.
	OnSessionLost func()
	// OnTouched is called for what another client changed, a moment after, and
	// OnForgot when anything may have changed, as when contact is lost. Only with
	// Remember. They must not wait for anything.
	OnTouched func(kind meta.KeyKind, ino uint64, name string)
	OnForgot  func()
	// OnStale is called with what Keeps said yes to and isn't known any more: all
	// of it once contact is lost. It must not wait for anything either.
	OnStale func([]Known)
	// OnSealed is called when the journal that a file had was taken away, by the
	// log's entry at. As with OnTouched, nothing may be asked of the client in it.
	OnSealed func(ino, at uint64)
	// Settle, if set, lets files be made here first in folders this client
	// holds: see Draft. It has to save a draft, by SaveDraft.
	Settle func(ctx context.Context, ino uint64) error
	// KeepLocks, if not 0, lets this client keep the locks of files whose locks it
	// asks for often, until another wants one or it hasn't used them for so long:
	// see keeplocks.go. Only with Remember. Before they are given back BeforeGive
	// is called, which has to save what was written to the file.
	KeepLocks  time.Duration
	BeforeGive func(ctx context.Context, ino uint64) error
}

type Client struct {
	cfg   Config
	log   *slog.Logger
	cache *chunkCache
	disk  *diskCache // nil without one
	mem   *memory    // nil when nothing is to be remembered
	ahead *ahead     // the same
	pages pages
	large *large
	folds *folds
	slots chan struct{} // for uploads
	here  here
	slow  slow
	upMem budget // for what is read of uploads and not stored yet

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	sess    *session
	opening chan struct{}
	info    *meta.Info
	room    roomSeen
	advice  map[uint32]*advice  // by bucket
	cuts    map[uint64]uint32   // chunk sizes by file, for those not remembered
	parts   map[meta.Hash]uint8 // how many were read, for the disk cache

	readOnly atomic.Pointer[[]uint32]
}

// ReadOnly says whether this client's key may only read a bucket, as far as is
// known. If it isn't yet, a change fails later, when it is saved.
func (c *Client) ReadOnly(bucket uint32) bool {
	l := c.readOnly.Load()
	return l != nil && slices.Contains(*l, bucket)
}

// Stay keeps a session open until ctx ends, for the masters to know that this one
// is there although nobody uses it.
func (c *Client) Stay(ctx context.Context) {
	for ctx.Err() == nil && c.ctx.Err() == nil {
		c.session(ctx)
		select {
		case <-time.After(RenewEvery):
		case <-ctx.Done():
		case <-c.ctx.Done():
		}
	}
}

// UploadRoom is how much memory there is for more of the uploads going on.
func (c *Client) UploadRoom() int64 { return c.upMem.left.Load() }

type session struct {
	id   uint64
	next uint64
	open map[uint64]bool // requests with no answer yet
	room chan struct{}   // closed when one of those got it, nil if nobody waits for that
	stop context.CancelFunc
	gone sync.Once
}

func New(cfg Config) *Client {
	if cfg.Patience <= 0 {
		cfg.Patience = 30 * time.Second
	}
	if cfg.CacheBytes <= 0 {
		cfg.CacheBytes = 128 << 20
		if cfg.DiskCache != "" {
			cfg.CacheBytes = 32 << 20 // for reading ahead
		}
	}
	if cfg.RememberAge <= 0 {
		cfg.RememberAge = 30 * time.Minute
	}
	if cfg.Uploads <= 0 {
		cfg.Uploads = 16
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	c := &Client{cfg: cfg, log: cfg.Logger, cache: newChunkCache(cfg.CacheBytes), slots: make(chan struct{}, cfg.Uploads)}
	c.upMem.left.Store(UploadBytes)
	c.ctx, c.cancel = context.WithCancel(context.Background())
	go c.cache.tidy(c.ctx, cfg.RememberAge)
	if cfg.DiskCache != "" {
		folder, size, err := ParseCache(cfg.DiskCache)
		if err == nil {
			c.disk, err = newDiskCache(folder, size, cfg.Plain, c.log)
		}
		if err != nil { // it works without
			c.log.Error("there is no disk cache", "error", err)
		}
	}
	c.large, c.folds = newLarge(c), newFolds(c)
	if cfg.Remember > 0 {
		c.ahead = newAhead(c) // before the memory, which tidies it
		c.mem = newMemory(c)
	}
	return c
}

// Close ends the session, which drops its locks, and gives the lease back: a
// program can end right after this, and others would wait until it runs out.
func (c *Client) Close() error {
	c.mu.Lock()
	s := c.sess
	c.sess = nil
	c.mu.Unlock()
	defer func() {
		c.cancel()
		if c.mem != nil {
			<-c.mem.left
		}
	}()
	if c.disk != nil {
		defer c.disk.close()
	}
	if s == nil {
		return nil
	}
	s.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _, err := c.command(ctx, meta.NewCommand("session-end", &meta.EndSession{ID: s.id}), nil)
	return err
}

// again says whether an error is of a kind that passes.
func again(err error) bool {
	var e *meta.Error
	if errors.As(err, &e) {
		return e.Code == meta.NotActive || e.Code == meta.Unavailable
	}
	return true // the network
}

func (c *Client) patience(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.cfg.Patience)
}

// wait pauses between attempts, longer each time.
func wait(ctx context.Context, try int) error {
	d := min(time.Duration(20<<min(try, 5))*time.Millisecond, 500*time.Millisecond)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// command repeats one command, unchanged, until it is answered. It returns
// Unknown when it gave up after an attempt that may have been made. The reply
// is nil when there was none, or it doesn't say what became of the change. The token is from before the last attempt.
func (c *Client) command(ctx context.Context, cmd *meta.Command, out any) (t token, r *meta.Reply, err error) {
	ctx, cancel := c.patience(ctx)
	defer cancel()
	maybe := false
	for try := 0; ; try++ {
		// One attempt is short, so a master that went silent costs little.
		one, stop := c.mem.attempt(ctx)
		var who uint64
		if t, who, _ = c.mem.begin(); cmd.Session != 0 && who != cmd.Watcher {
			// Another master knows this client by another number. Under the old
			// one it would wait for the folders this client holds itself. But it
			// mustn't hold one by a change that may have been made long ago:
			// others can have learned since what is in it.
			cmd.Watcher, cmd.Hold = who, 0
		}
		r, err = c.cfg.Cluster.Command(one, cmd)
		stop()
		if err == nil {
			c.mem.news(who, r.News)
			if r.Err != nil {
				if r.Err.Code == meta.NoSession && maybe {
					return t, nil, &Unknown{r.Err} // so that all from before is forgotten
				}
				return t, r, r.Err
			}
			if out != nil && len(r.Body) > 0 { // some have nothing to say in some cases
				return t, r, meta.Decode(r.Body, out)
			}
			return t, r, nil
		}
		if !again(err) {
			if meta.CodeOf(err) == meta.Full {
				c.mu.Lock()
				c.room = roomSeen{at: time.Now(), full: err, tight: time.Now()}
				c.mu.Unlock()
			}
			return t, nil, err
		}
		if code := meta.CodeOf(err); code != meta.NotActive {
			maybe = true
			// Done or not, it isn't to be refused for this now.
			cmd.Rely, cmd.Again = nil, true
		}
		c.cfg.Cluster.Elsewhere()
		if wait(ctx, try) != nil {
			if maybe {
				return t, nil, &Unknown{err}
			}
			return t, nil, &meta.Error{Code: meta.Unavailable, Text: err.Error()}
		}
	}
}

// Unknown means a change may or may not have been made.
type Unknown struct{ Err error }

func (u *Unknown) Error() string { return "it isn't known whether this was done: " + u.Err.Error() }
func (u *Unknown) Unwrap() error { return u.Err }

// Do makes a change exactly once, however often it has to be asked for.
func (c *Client) Do(ctx context.Context, op string, body, out any) error {
	_, _, err := c.do(ctx, op, body, out, nil)
	return err
}

// do is Do, and says which entry of the log it was, 0 if that isn't known.
func (c *Client) do(ctx context.Context, op string, body, out any, x *extra) (token, uint64, error) {
	if x == nil {
		x = &extra{}
	}
	defer timing.Of("command " + op).Since(time.Now())
	for try := 0; ; try++ {
		s, err := c.session(ctx)
		if err != nil {
			return token{}, 0, err
		}
		// This session can be newer than the locks that the change was to be made
		// under. OnSessionLost ended ctx then, before there was a new one.
		if ctx.Err() != nil {
			return token{}, 0, ctx.Err()
		}
		cmd := meta.NewCommand(op, body)
		cmd.Rely, cmd.Hold = x.rely, x.hold
		_, cmd.Watcher, _ = c.mem.begin()
		x.who, x.sess = cmd.Watcher, s.id
		seq, done, err := c.number(ctx, s)
		if err != nil {
			return token{}, 0, err
		}
		cmd.Session, cmd.Seq, cmd.Done = s.id, seq, done

		t, r, err := c.command(ctx, cmd, out)
		if err == nil && x.done != nil {
			x.done()
		}
		c.mem.changed(t, r)
		if e := (*meta.Error)(nil); r != nil && errors.As(err, &e) && e.Code == meta.JournalGone {
			c.mem.gone(e.Ino, r.Index)
		}
		c.mu.Lock()
		if delete(s.open, seq); s.room != nil {
			close(s.room)
			s.room = nil
		}
		c.mu.Unlock()
		if meta.CodeOf(err) == meta.NoSession {
			c.lost(s)
			var u *Unknown
			// Refused at the first attempt, it can't have been made before.
			// But what was to be done under the old session's locks must not be
			// done without them: OnSessionLost ends such requests' contexts.
			if !errors.As(err, &u) && try < 3 && ctx.Err() == nil {
				continue
			}
		}
		if r == nil {
			return t, 0, err
		}
		x.held = r.Held
		return t, r.Index, err
	}
}

// number gives a request its number, and says up to which all have their answer.
// The masters keep the answers to those after that, and not for ever more: so
// while a request has none, only so many can come after it.
func (c *Client) number(ctx context.Context, s *session) (seq, done uint64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		seq = s.next + 1
		done = s.next
		for q := range s.open {
			done = min(done, q-1)
		}
		if seq-done <= meta.MaxAnswers {
			s.next = seq
			s.open[seq] = true
			return seq, done, nil
		}
		if s.room == nil {
			s.room = make(chan struct{})
		}
		room := s.room
		c.mu.Unlock()
		select {
		case <-room:
		case <-ctx.Done():
		}
		c.mu.Lock()
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
	}
}

// lost gives a session up. It returns, to whoever calls it, after OnSessionLost
// has: until then no new session is begun.
func (c *Client) lost(s *session) {
	s.gone.Do(func() {
		s.stop()
		c.log.Warn("the session ended", "session", s.id)
		c.mem.sessionEnded(s.id)
		if c.cfg.OnSessionLost != nil {
			c.cfg.OnSessionLost()
		}
		c.mu.Lock()
		if c.sess == s {
			c.sess = nil
		}
		c.mu.Unlock()
	})
}

// session returns the session, opening one if there is none.
func (c *Client) session(ctx context.Context) (*session, error) {
	for {
		c.mu.Lock()
		if c.sess != nil {
			defer c.mu.Unlock()
			return c.sess, nil
		}
		if ch := c.opening; ch != nil {
			c.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		c.opening = ch
		c.mu.Unlock()

		var ms meta.Session
		// Opening twice is harmless: the later one ends the earlier.
		_, _, err := c.command(ctx, meta.NewCommand("session-open", &meta.OpenSession{Gateway: c.cfg.Gateway, Kind: c.cfg.Kind}), &ms)
		c.mu.Lock()
		c.opening = nil
		close(ch)
		if err != nil {
			c.mu.Unlock()
			return nil, fmt.Errorf("opening a session: %w", err)
		}
		sctx, stop := context.WithCancel(c.ctx)
		s := &session{id: ms.ID, open: map[uint64]bool{}, stop: stop}
		c.sess = s
		c.mu.Unlock()
		go c.renew(sctx, s)
		return s, nil
	}
}

// RenewEvery is how often a session is renewed, well within how long it lasts.
const RenewEvery = 15 * time.Second

func (c *Client) renew(ctx context.Context, s *session) {
	t := time.NewTicker(RenewEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
		_, _, err := c.command(ctx, meta.NewCommand("session-renew", &meta.RenewSession{ID: s.id}), nil)
		if meta.CodeOf(err) == meta.NoSession {
			c.lost(s)
			return
		}
	}
}

// Query reads, from a master that has every change acknowledged before the call.
func (c *Client) Query(ctx context.Context, name string, q, out any) error {
	_, _, err := c.query(ctx, name, q, out)
	return err
}

// query is Query, and says up to which entry of the log the answer goes.
func (c *Client) query(ctx context.Context, name string, q, out any) (token, uint64, error) {
	defer timing.Of("query " + name).Since(time.Now())
	ctx, cancel := c.patience(ctx)
	defer cancel()
	r := &meta.Query{Name: name, Body: meta.Encode(q)}
	if by := byOf(ctx); by != nil && by.Taker {
		r.Taking = by.ID
	}
	for try := 0; ; try++ {
		one, stop := c.mem.attempt(ctx)
		var t token
		t, r.Watcher, r.Leased = c.mem.begin()
		r.Session = c.sessionNow()
		a, err := c.cfg.Cluster.Query(one, r)
		if err == nil && r.Leased && !c.mem.still(t) {
			// The master may not have been the active one any more.
			r.Leased = false
			t, r.Watcher, _ = c.mem.begin()
			a, err = c.cfg.Cluster.Query(one, r)
		}
		stop()
		if err == nil && a.Err != nil {
			return t, a.Index, a.Err
		}
		if err == nil {
			return t, a.Index, meta.Decode(a.Body, out)
		}
		if !again(err) {
			return t, 0, err
		}
		c.cfg.Cluster.Elsewhere()
		if wait(ctx, try) != nil {
			return t, 0, &meta.Error{Code: meta.Unavailable, Text: err.Error()}
		}
	}
}

// ChunkSize is the size files are cut in where the bucket has none of its own.
func (c *Client) ChunkSize(ctx context.Context) (int, error) {
	c.mu.Lock()
	i := c.info
	c.mu.Unlock()
	if i == nil {
		i = new(meta.Info)
		if err := c.Query(ctx, "info", &meta.QInfo{}, i); err != nil {
			return 0, err
		}
		if i.ChunkSize == 0 {
			return 0, &meta.Error{Code: meta.Unavailable, Text: "the cluster isn't set up yet"}
		}
		c.mu.Lock()
		c.info = i
		c.mu.Unlock()
	}
	return int(i.ChunkSize), nil
}
