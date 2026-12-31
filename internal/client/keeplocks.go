package client

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// Programs such as SQLite lock a file several times for each change, and each
// lock is a change at the masters. So this client keeps the locks of a file it
// uses that way: the log then says that they are its session's to give, and it
// gives them out here, without asking, until another client wants one.
//
// Two things have to be true for that at the moment a lock is given. The session
// lasts: with it all its locks go, and what was written under them is refused.
// And there is a lease: a client that was cut off can't know whether its session
// has ended. Without one it asks the masters again, and waits for them.

const (
	keepAfter  = 2               // locks asked for within
	keepWithin = 2 * time.Second // this time, and they are kept
	keepAgain  = 5 * time.Second // not before, once others wanted them
	keepMost   = 10_000          // files
)

// keeping is part of memory, and under its mutex.
type keeping struct {
	files map[uint64]*keptFile
	kept  int    // of those, how many are kept
	ended uint64 // the last session that did
}

type keptFile struct {
	session uint64        // that keeps them, 0 for none
	id      uint64        // the watcher as which that is certain, 0 if it has to be asked
	locks   []meta.Lock   // given out here
	used    time.Duration // last

	// While the masters are asked to have them kept, or they are given back, busy
	// is set, and closed after it. asking counts requests of the usual kind, that
	// must not overlap with either.
	busy   chan struct{}
	asking int
	// Noted while busy: that others want the locks, and that news of the end of a
	// session was heard or missed.
	wanted, doubt bool
	// since is which time they are kept: see meta.GiveLocks.
	since uint64
	maybe bool // the answer to a request to keep them never came

	n    int // locks asked for from
	from time.Duration
	not  time.Duration // to be kept before then
}

func (m *memory) keeps() bool { return m != nil && m.c.cfg.KeepLocks > 0 }

// file returns what is known of a file's locks. m.mu is held.
func (k *keeping) file(ino uint64) *keptFile {
	f := k.files[ino]
	if f == nil {
		if len(k.files) >= keepMost {
			for n, x := range k.files {
				if x.session == 0 && !x.maybe && x.busy == nil && x.asking == 0 {
					delete(k.files, n)
				}
			}
		}
		if k.files == nil {
			k.files = map[uint64]*keptFile{}
		}
		f = &keptFile{}
		k.files[ino] = f
	}
	return f
}

// sure says whether locks can be given out here now. m.mu is held.
func (m *memory) sure(f *keptFile) bool { return f.session != 0 && m.good() && f.id == m.id }

// calm waits until nothing is being done about who keeps a file's locks, and
// returns it with m.mu held.
func (m *memory) calm(ctx context.Context, ino uint64) (*keptFile, error) {
	for {
		m.mu.Lock()
		f := m.keep.file(ino)
		if f.busy == nil {
			return f, nil
		}
		busy := f.busy
		m.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (f *keptFile) begin() { f.busy, f.wanted, f.doubt = make(chan struct{}), false, false }

func (f *keptFile) done() { close(f.busy); f.busy = nil }

// give gives out a lock here, or says what is in the way. m.mu is held.
func (f *keptFile) give(l meta.Lock) error {
	l.Session, f.used = f.session, watch.Now()
	if x := meta.Conflict(f.locks, &l); x != nil {
		y := *x
		return &meta.Error{Code: meta.Locked, Lock: &y}
	}
	if len(f.locks) >= meta.MaxLocks {
		return &meta.Error{Code: meta.TooBig, Text: "locks on one file"}
	}
	f.locks = meta.WithLock(f.locks, l)
	return nil
}

// Lock takes a lock, or returns a meta.Locked error with the one in the way.
func (c *Client) Lock(ctx context.Context, ino uint64, l meta.Lock) error {
	_, err := c.TakeLock(ctx, ino, l)
	return err
}

// TakeLock is Lock, and says whether the lock was given by this client itself:
// then nobody else has had one since the last.
func (c *Client) TakeLock(ctx context.Context, ino uint64, l meta.Lock) (here bool, err error) {
	m := c.mem
	if !m.keeps() {
		if err := c.settle(ctx, ino); err != nil {
			return false, err
		}
		return false, c.Do(ctx, "lock", &meta.TakeLock{Ino: ino, Lock: l}, nil)
	}
	for {
		f, err := m.calm(ctx, ino)
		if err != nil {
			return false, err
		}
		if m.sure(f) {
			err := f.give(l)
			m.mu.Unlock()
			return true, err
		}
		now := watch.Now()
		if now-f.from > keepWithin {
			f.n, f.from = 0, now
		}
		f.n++
		keep := f.session != 0 || f.maybe || f.n >= keepAfter && now >= f.not && f.asking == 0 && m.good() && m.keep.kept < keepMost
		if keep {
			f.begin()
		} else {
			f.asking++
		}
		m.mu.Unlock()

		if err = c.settle(ctx, ino); err != nil || !keep {
			if err == nil {
				err = c.Do(ctx, "lock", &meta.TakeLock{Ino: ino, Lock: l}, nil)
			}
			m.mu.Lock()
			if keep {
				f.done()
			} else {
				f.asking--
			}
			m.mu.Unlock()
			return false, err
		}
		again, err := c.askKeep(ctx, ino, f, l)
		if !again {
			return false, err
		}
	}
}

// askKeep asks for a lock and to keep the file's, or whether that is still so.
// Without a lock it only asks. The caller has begun it.
func (c *Client) askKeep(ctx context.Context, ino uint64, f *keptFile, l meta.Lock) (again bool, err error) {
	m := c.mem
	var r meta.LockTaken
	x := &extra{}
	t, _, err := c.do(ctx, "lock", &meta.TakeLock{Ino: ino, Lock: l, Keep: true}, &r, x)
	m.mu.Lock()
	defer m.mu.Unlock()
	defer f.done()
	if err != nil {
		var u *Unknown
		f.maybe = f.maybe && meta.CodeOf(err) == meta.Unavailable || errors.As(err, &u)
		return false, err
	}
	f.maybe = false
	if x.sess <= m.keep.ended {
		// The answer is from before the session ended, and the lock went with it.
		return true, nil
	}
	if r.Kept == 0 {
		m.unkept(f)
		return false, nil
	}
	if f.session == 0 || f.since != r.Kept {
		m.unkept(f)
		m.keep.kept++
		f.session, f.since, f.locks = x.sess, r.Kept, r.Locks
	}
	f.id, f.used = 0, watch.Now()
	if t.era == m.era && !f.doubt { // else it may have ended meanwhile
		f.id = m.id
	}
	if l != (meta.Lock{}) {
		err = f.give(l)
	}
	if f.wanted {
		go m.giveLocks(ino, f.session)
	}
	return false, err
}

// keptFile is calm, and sees that it is known whether the locks are kept.
func (c *Client) keptFile(ctx context.Context, ino uint64) (*keptFile, error) {
	for {
		f, err := c.mem.calm(ctx, ino)
		if err != nil || !f.maybe || f.session != 0 {
			return f, err
		}
		f.begin()
		c.mem.mu.Unlock()
		if _, err := c.askKeep(ctx, ino, f, meta.Lock{}); err != nil {
			return nil, err
		}
	}
}

// unkept notes that a file's locks aren't kept here. m.mu is held.
func (m *memory) unkept(f *keptFile) {
	if f.session != 0 {
		m.keep.kept--
	}
	f.session, f.since, f.id, f.locks = 0, 0, 0, nil
}

// Unlock gives a lock back.
func (c *Client) Unlock(ctx context.Context, ino uint64, l meta.Lock) error {
	m := c.mem
	if !m.keeps() {
		return c.Do(ctx, "unlock", &meta.DropLock{Ino: ino, Lock: l}, nil)
	}
	f, err := c.keptFile(ctx, ino)
	if err != nil {
		return err
	}
	if f.session != 0 {
		// Without a lease as well: it is one lock less, whatever else is so.
		l.Session, f.used = f.session, watch.Now()
		f.locks = meta.WithoutLock(f.locks, &l)
		m.mu.Unlock()
		return nil
	}
	f.asking++
	m.mu.Unlock()
	err = c.Do(ctx, "unlock", &meta.DropLock{Ino: ino, Lock: l}, nil)
	m.mu.Lock()
	f.asking--
	m.mu.Unlock()
	return err
}

// UnlockAll drops all locks of one of a client's owners, or of the client.
func (c *Client) UnlockAll(ctx context.Context, r *meta.DropLocks) error {
	if m := c.mem; m.keeps() {
		m.mu.Lock()
		var l []uint64
		for ino, f := range m.keep.files {
			if f.session != 0 || f.maybe || f.busy != nil {
				l = append(l, ino)
			}
		}
		m.mu.Unlock()
		for _, ino := range l {
			f, err := c.keptFile(ctx, ino)
			if err != nil {
				return err
			}
			f.locks = slices.DeleteFunc(f.locks, func(l meta.Lock) bool { return l.Client == r.Client && (r.All || l.Owner == r.Owner) })
			m.mu.Unlock()
		}
	}
	return c.Do(ctx, "unlock-all", r, nil)
}

// TestLock returns the lock of another owner that is in the way of l, nil for none.
func (c *Client) TestLock(ctx context.Context, ino uint64, l meta.Lock) (*meta.Lock, error) {
	m := c.mem
	here := func() (x *meta.Lock, sure bool, err error) {
		if !m.keeps() {
			return nil, false, nil
		}
		f, err := c.keptFile(ctx, ino)
		if err != nil {
			return nil, false, err
		}
		defer m.mu.Unlock()
		if l.Session = f.session; f.session != 0 {
			if y := meta.Conflict(f.locks, &l); y != nil {
				z := *y
				x = &z
			}
		}
		return x, m.sure(f), nil
	}
	if x, sure, err := here(); err != nil || sure {
		return x, err
	}
	s, err := c.session(ctx)
	if err != nil {
		return nil, err
	}
	l.Session = s.id
	r, err := ask[meta.LockReply](c, ctx, "test-lock", &meta.QTestLock{Ino: ino, Lock: l})
	if err != nil {
		return nil, err
	}
	if r.Lock != nil {
		return r.Lock, nil
	}
	x, _, err := here() // which others can't have changed
	return x, err
}

// lockEnded is told that the session that kept a file's locks has ended, before
// anybody else can have one. m.mu is held.
func (m *memory) lockEnded(ino uint64) {
	if f := m.keep.files[ino]; f != nil {
		f.id, f.doubt = 0, true // asking again tells all who have to know
	}
}

// sessionEnded forgets what a session kept.
func (m *memory) sessionEnded(id uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keep.ended = max(m.keep.ended, id)
	for _, f := range m.keep.files {
		if f.session == id {
			m.unkept(f)
		}
	}
}

// locksWanted deals with files whose locks others want. m.mu is held.
func (m *memory) locksWanted(l []uint64) {
	if !m.keeps() {
		return
	}
	for _, ino := range l {
		f := m.keep.file(ino)
		switch {
		case f.busy != nil:
			f.wanted = true
		case f.session != 0:
			go m.giveLocks(ino, f.session)
		case !f.maybe && f.not > watch.Now(): // it was given back just now
		default: // it isn't known here
			f.begin()
			f.wanted = true
			go m.c.askKeep(m.c.ctx, ino, f, meta.Lock{})
		}
	}
}

// idleLocks gives back those of files that nobody locks any more. m.mu is held.
func (m *memory) idleLocks() {
	now := watch.Now()
	for ino, f := range m.keep.files {
		switch {
		case f.busy != nil || f.asking > 0:
		case f.session == 0 && !f.maybe && now > max(f.not, f.from+keepWithin):
			delete(m.keep.files, ino)
		case f.session != 0 && len(f.locks) == 0 && now-f.used > m.c.cfg.KeepLocks:
			go m.giveLocks(ino, f.session)
		}
	}
}

// fullAgain is after what time locks are given back that couldn't be, as there was
// no room to save what was written under them.
const fullAgain = time.Second

// giveLocks tells the masters which locks of a file are given out here, and
// keeps them no longer. Whoever wants one here waits, and then asks the masters.
// What was written under a lock is saved first, before anybody else can have it.
func (m *memory) giveLocks(ino, session uint64) {
	m.mu.Lock()
	f := m.keep.files[ino]
	if f == nil || f.session != session || f.busy != nil {
		m.mu.Unlock()
		return
	}
	f.begin()
	since := f.since
	m.mu.Unlock()
	last := func() bool { // of the session
		m.mu.Lock()
		defer m.mu.Unlock()
		return f.session != session
	}
	ctx := m.c.ctx
	try := func(fn func() error) bool {
		for n := 0; ctx.Err() == nil && !last(); n++ {
			if fn() == nil {
				return true
			}
			wait(ctx, n)
		}
		return false
	}
	full := false
	ready := try(func() error {
		if b := m.c.cfg.BeforeGive; b != nil {
			err := b(ctx, ino)
			if full = meta.CodeOf(err) == meta.Full; !full {
				return err
			}
		}
		return nil
	})
	if full {
		// That can take long, and those who use the file here needn't wait for it.
		m.mu.Lock()
		f.done()
		m.mu.Unlock()
		time.AfterFunc(fullAgain, func() { m.giveLocks(ino, session) })
		return
	}
	if ready {
		m.mu.Lock()
		locks := slices.Clone(f.locks)
		m.mu.Unlock()
		// With another session it would do nothing, as that keeps none of these.
		try(func() error {
			err := m.c.Do(ctx, "lock-give", &meta.GiveLocks{Ino: ino, Kept: since, Locks: locks}, nil)
			if code := meta.CodeOf(err); code == meta.Stale || code == meta.Denied {
				return nil // the file is gone, or no business of this client any more
			}
			return err
		})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unkept(f)
	f.n, f.not = 0, watch.Now()+keepAgain
	f.done()
}
