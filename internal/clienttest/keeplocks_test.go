package clienttest

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// keeper is a client that keeps locks, as a mount does.
type keeper struct {
	*client.Client
	cut  atomic.Bool
	lost atomic.Int64 // sessions
	give atomic.Pointer[func(ino uint64) error]
}

func (c *Cluster) keeper(name string, patience, idle time.Duration) *keeper {
	k := &keeper{}
	k.Client = client.New(client.Config{Cluster: cutOff{c, &k.cut}, Gateway: name, Kind: "test", Patience: patience, Remember: 1 << 20,
		KeepLocks: idle, OnSessionLost: func() { k.lost.Add(1) },
		BeforeGive: func(_ context.Context, ino uint64) error {
			if f := k.give.Load(); f != nil {
				return (*f)(ino)
			}
			return nil
		}})
	return k
}

// locking is a cluster with a file, whose requests are counted.
type locking struct {
	*testing.T
	c    *Cluster
	ino  uint64
	on   atomic.Pointer[func(string) error]
	cmds atomic.Int64 // about locks
}

func newLocking(t *testing.T) *locking {
	t.Parallel()
	c, err := New(t.TempDir(), 1, 4096)
	if err != nil {
		t.Fatal(err)
	}
	l := &locking{T: t, c: c}
	c.Fail = func(what string) error {
		switch what {
		case "command:lock", "command:unlock", "query:test-lock", "command:lock-give":
			l.cmds.Add(1)
		}
		if f := l.on.Load(); f != nil {
			return (*f)(what)
		}
		return nil
	}
	t.Cleanup(c.Close)
	cl := c.Client("maker")
	t.Cleanup(func() { cl.Close() })
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 1})
	l.must(err)
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "db", Kind: meta.File, Mode: 0644})
	l.must(err)
	l.ino = i.Ino
	return l
}

func (l *locking) hook(f func(string) error) { l.on.Store(&f) }

func (l *locking) must(err error) {
	l.Helper()
	if err != nil {
		l.Fatal(err)
	}
}

func (l *locking) keeper(name string) *keeper {
	k := l.c.keeper(name, 5*time.Second, time.Minute)
	l.Cleanup(func() { l.on.Store(nil); k.cut.Store(false); k.Close() })
	return k
}

var all = meta.Lock{Client: "p", Owner: "1", End: 100, Exclusive: true}

func by(owner string) meta.Lock { x := all; x.Owner = owner; return x }

// kept has a client keep the locks of the file. It has none then.
func (l *locking) kept(k *keeper) {
	l.Helper()
	for range 100 {
		here, err := k.TakeLock(l.Context(), l.ino, all)
		l.must(err)
		l.must(k.Unlock(l.Context(), l.ino, all))
		if here {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	l.Fatal("the locks were never kept")
}

// TestKeptLocks: who keeps the locks of a file asks nobody, others get what is
// free and are refused what isn't, and what was written is saved before.
func TestKeptLocks(t *testing.T) {
	l := newLocking(t)
	ctx := t.Context()
	a, b := l.keeper("a"), l.c.Client("b")
	defer b.Close()
	l.kept(a)
	n := l.cmds.Load()
	for i := range 100 {
		x := by(fmt.Sprint(i % 3))
		l.must(a.Lock(ctx, l.ino, x))
		if err := a.Lock(ctx, l.ino, by("other")); meta.CodeOf(err) != meta.Locked {
			t.Fatalf("a second owner here got it: %v", err)
		}
		if c, err := a.TestLock(ctx, l.ino, by("other")); err != nil || c == nil || c.Owner != x.Owner {
			t.Fatalf("in the way is %v: %v", c, err)
		}
		l.must(a.Unlock(ctx, l.ino, x))
	}
	if n != l.cmds.Load() {
		t.Errorf("%d requests about locks that are kept", l.cmds.Load()-n)
	}
	l.must(a.Lock(ctx, l.ino, all))
	var saved atomic.Bool
	f := func(uint64) error {
		time.Sleep(50 * time.Millisecond)
		saved.Store(true)
		return nil
	}
	a.give.Store(&f)
	c, err := b.TestLock(ctx, l.ino, by("b"))
	if err != nil || c == nil || c.Kept != 0 || c.Owner != "1" || c.End != 100 {
		t.Errorf("others are told that %+v is in the way: %v", c, err)
	}
	if !saved.Load() {
		t.Error("what was written wasn't saved before others could take locks")
	}
	if err := b.Lock(ctx, l.ino, by("b")); meta.CodeOf(err) != meta.Locked {
		t.Errorf("another got a lock that is taken: %v", err)
	}
	free := by("b")
	free.Start, free.End = 100, 200
	l.must(b.Lock(ctx, l.ino, free))
	if here, err := a.TakeLock(ctx, l.ino, free); here || meta.CodeOf(err) != meta.Locked {
		t.Errorf("the one who kept them gave out another's lock: %v %v", here, err)
	}
	l.must(a.Unlock(ctx, l.ino, all))
	l.must(b.Lock(ctx, l.ino, by("b")))
}

// TestKeptByNobody: a file on which another has a lock isn't kept, wherever that
// lock is, as giving it back would have to go through who keeps them.
func TestKeptByNobody(t *testing.T) {
	l := newLocking(t)
	a, b := l.keeper("a"), l.c.Client("b")
	defer b.Close()
	far := by("b")
	far.Start, far.End = 500, 600
	l.must(b.Lock(t.Context(), l.ino, far))
	for range 10 {
		here, err := a.TakeLock(t.Context(), l.ino, all)
		l.must(err)
		l.must(a.Unlock(t.Context(), l.ino, all))
		l.must(l.c.State.View(func(v *meta.View) error {
			if here || v.KeptBy(l.ino) != 0 {
				t.Fatal("kept although another has a lock")
			}
			return nil
		}))
		time.Sleep(20 * time.Millisecond)
	}
	l.must(b.Unlock(t.Context(), l.ino, far))
	l.kept(a)
}

// TestKeptEndedMeanwhile: the session ends after it was given a lock, and the
// client learns that before it gets the answer. The lock isn't one then.
func TestKeptEndedMeanwhile(t *testing.T) {
	l := newLocking(t)
	ctx := t.Context()
	a, b := l.keeper("a"), l.c.Client("b")
	defer b.Close()
	var once atomic.Bool
	l.must(a.Lock(ctx, l.ino, all))
	l.must(a.Unlock(ctx, l.ino, all))
	a.Remembered(l.ino)
	time.Sleep(50 * time.Millisecond)
	l.hook(func(what string) error {
		if what == "after:command:lock" && once.CompareAndSwap(false, true) {
			var id uint64
			l.c.State.View(func(v *meta.View) error { id = v.KeptBy(l.ino); return nil })
			if id == 0 {
				t.Error("this tests nothing: the locks aren't kept")
			}
			l.c.Apply(meta.NewCommand("session-end", &meta.EndSession{ID: id}))
			a.Do(ctx, "unlock-all", &meta.DropLocks{Client: "nobody"}, nil) // which learns it
		}
		return nil
	})
	l.must(a.Lock(ctx, l.ino, all))
	if a.lost.Load() != 1 {
		t.Errorf("the session was lost %d times", a.lost.Load())
	}
	if err := b.Lock(ctx, l.ino, by("b")); meta.CodeOf(err) != meta.Locked {
		t.Errorf("another got the lock as well: %v", err)
	}
}

// TestKeptIdle: they are given back when nobody uses them, but not while a lock
// is taken.
func TestKeptIdle(t *testing.T) {
	l := newLocking(t)
	a := l.c.keeper("a", 5*time.Second, 300*time.Millisecond)
	defer a.Close()
	keeps := func() (by uint64) {
		l.must(l.c.State.View(func(v *meta.View) error { by = v.KeptBy(l.ino); return nil }))
		return by
	}
	l.kept(a)
	l.must(a.Lock(t.Context(), l.ino, all))
	time.Sleep(time.Second)
	if keeps() == 0 {
		t.Error("given back while a lock was taken")
	}
	l.must(a.Unlock(t.Context(), l.ino, all))
	time.Sleep(time.Second)
	if keeps() != 0 {
		t.Error("kept although nobody uses them")
	}
}

// TestKeptCutOff: without a lease no lock is given out. While the session lasts
// nobody else gets one, as some may be taken, and after it all can.
func TestKeptCutOff(t *testing.T) {
	l := newLocking(t)
	ctx := t.Context()
	a, b := l.c.keeper("a", 500*time.Millisecond, time.Minute), l.c.Client("b")
	defer a.Close()
	defer b.Close()
	l.kept(a)
	l.must(a.Lock(ctx, l.ino, all))
	var session uint64
	l.must(l.c.State.View(func(v *meta.View) error { session = v.KeptBy(l.ino); return nil }))
	a.cut.Store(true)
	time.Sleep(watch.Over)
	if here, err := a.TakeLock(ctx, l.ino, by("2")); here || err == nil {
		t.Errorf("a lock was given out without a lease: %v", err)
	}
	if err := b.Lock(ctx, l.ino, by("b")); meta.CodeOf(err) != meta.Locked {
		t.Errorf("another got a lock while the session lasts: %v", err)
	}
	if r, err := l.c.Apply(meta.NewCommand("session-end", &meta.EndSession{ID: session})); err != nil || r.Err != nil {
		t.Fatal(err, r)
	}
	l.must(b.Lock(ctx, l.ino, by("b")))
	a.cut.Store(false)
	// Whatever it is asked first, it learns that its locks are gone.
	here, err := a.TakeLock(ctx, l.ino, by("2"))
	if here || err == nil {
		t.Errorf("it gave out a lock that another has: %v", err)
	}
	if a.lost.Load() != 1 {
		t.Errorf("it was told %d times that its locks are lost", a.lost.Load())
	}
}

// TestKeptSessionEnds: when its session ends while the keeper has a lease, nobody
// gets a lock before it knows.
func TestKeptSessionEnds(t *testing.T) {
	l := newLocking(t)
	ctx := t.Context()
	b := l.c.Client("b")
	defer b.Close()
	for n := range 10 {
		a := l.keeper(fmt.Sprint("a", n))
		l.kept(a)
		var session uint64
		l.must(l.c.State.View(func(v *meta.View) error { session = v.KeptBy(l.ino); return nil }))
		if r, err := l.c.Apply(meta.NewCommand("session-end", &meta.EndSession{ID: session})); err != nil || r.Err != nil {
			t.Fatal(err, r)
		}
		l.must(b.Lock(ctx, l.ino, by("b")))
		if here, err := a.TakeLock(ctx, l.ino, by("2")); here || meta.CodeOf(err) != meta.Locked {
			t.Fatalf("it gave out a lock that another has: %v %v", here, err)
		}
		l.must(b.Unlock(ctx, l.ino, by("b")))
	}
}

// TestKeptLostAnswer: the answer that says that the locks are kept gets lost for
// good, so the masters know it and the client doesn't.
func TestKeptLostAnswer(t *testing.T) {
	for _, what := range []string{"lock", "unlock", "test", "another"} {
		t.Run(what, func(t *testing.T) {
			l := newLocking(t)
			ctx := t.Context()
			a, b := l.c.keeper("a", 300*time.Millisecond, time.Minute), l.c.Client("b")
			defer a.Close()
			defer b.Close()
			l.must(a.Lock(ctx, l.ino, all)) // the usual way
			a.Remembered(l.ino)
			time.Sleep(50 * time.Millisecond) // for a lease
			l.hook(func(w string) error {
				if w == "after:command:lock" {
					return errors.New("lost")
				}
				return nil
			})
			other := by("2")
			other.Start, other.End = 200, 300
			err := a.Lock(ctx, l.ino, other)
			l.on.Store(nil)
			var u *client.Unknown
			if !errors.As(err, &u) {
				t.Fatalf("the lock came to %v", err)
			}
			var kept uint64
			l.must(l.c.State.View(func(v *meta.View) error { kept = v.KeptBy(l.ino); return nil }))
			if kept == 0 {
				t.Fatal("this tests nothing: the locks aren't kept")
			}
			switch what {
			case "lock":
				l.must(a.Lock(ctx, l.ino, other))
			case "unlock":
				l.must(a.Unlock(ctx, l.ino, all))
				l.must(a.Unlock(ctx, l.ino, other))
				l.must(b.Lock(ctx, l.ino, by("b")))
				return
			case "test":
				if c, err := a.TestLock(ctx, l.ino, by("3")); err != nil || c == nil || c.Owner != "1" {
					t.Errorf("in the way is %v: %v", c, err)
				}
			}
			// The first one is still taken, whatever became of the other.
			if err := b.Lock(ctx, l.ino, by("b")); meta.CodeOf(err) != meta.Locked {
				t.Errorf("another got a lock that is taken: %v", err)
			}
		})
	}
}

// TestKeptNewMaster: they stay kept, no new one is given out before that is
// certain, and others get them back from it as before.
func TestKeptNewMaster(t *testing.T) {
	l := newLocking(t)
	ctx := t.Context()
	a, b := l.keeper("a"), l.c.Client("b")
	defer b.Close()
	l.kept(a)
	l.must(a.Lock(ctx, l.ino, all))
	l.c.NewMaster()
	if here, err := a.TakeLock(ctx, l.ino, by("2")); here && meta.CodeOf(err) != meta.Locked {
		t.Errorf("a lock that is taken was given: %v", err)
	}
	if err := b.Lock(ctx, l.ino, by("b")); meta.CodeOf(err) != meta.Locked {
		t.Errorf("another got a lock that is taken: %v", err)
	}
	l.must(a.Unlock(ctx, l.ino, all))
	l.must(b.Lock(ctx, l.ino, by("b")))
}

// TestKeptByOneAtATime has clients and their programs lock a file at random, with
// answers lost, clients cut off, sessions ended and new masters. Two never have a
// lock at once, unless the session of the one that had it first has ended.
func TestKeptByOneAtATime(t *testing.T) {
	l := newLocking(t)
	const clients, programs = 3, 3
	ks := make([]*keeper, clients)
	for n := range ks {
		ks[n] = l.c.keeper(fmt.Sprint("k", n), 3*time.Second, time.Minute)
		defer ks[n].Close()
	}
	l.hook(func(what string) error {
		if (what == "after:command:lock" || what == "after:command:unlock" || what == "after:command:lock-give" || what == "command:lock-give") && rand.IntN(20) == 0 {
			return errors.New("lost")
		}
		return nil
	})
	stop := time.Now().Add(12 * time.Second)
	var mu sync.Mutex
	type has struct {
		k      *keeper
		lost   int64
		id     string
		waived bool // its session was ended
	}
	var holder *has
	var got, here atomic.Int64
	var wg sync.WaitGroup
	for n, k := range ks {
		for p := range programs {
			wg.Go(func() {
				me := by(fmt.Sprint(n, "-", p))
				for time.Now().Before(stop) {
					lost := k.lost.Load()
					h, err := k.TakeLock(t.Context(), l.ino, me)
					if err != nil {
						time.Sleep(time.Duration(rand.IntN(5)) * time.Millisecond)
						continue
					}
					got.Add(1)
					if h {
						here.Add(1)
					}
					x := &has{k: k, lost: lost, id: me.Owner}
					mu.Lock()
					if o := holder; o != nil && o.k.lost.Load() == o.lost && !o.waived {
						t.Errorf("%s got a lock that %s has", x.id, o.id)
					}
					holder = x
					mu.Unlock()
					if rand.IntN(10) == 0 {
						time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
					}
					mu.Lock()
					if holder == x {
						holder = nil
					}
					mu.Unlock()
					for k.Unlock(t.Context(), l.ino, me) != nil && time.Now().Before(stop.Add(5*time.Second)) {
						time.Sleep(time.Millisecond)
					}
					if n != 0 || p != 0 || rand.IntN(200) == 0 { // the first client's gets to keep them
						time.Sleep(time.Duration(rand.IntN(800)) * time.Millisecond)
					}
				}
			})
		}
	}
	for time.Now().Before(stop) {
		time.Sleep(time.Duration(500+rand.IntN(1000)) * time.Millisecond)
		switch k := ks[rand.IntN(clients)]; rand.IntN(3) {
		case 0:
			k.cut.Store(true)
			time.Sleep(time.Duration(rand.IntN(2000)) * time.Millisecond)
			k.cut.Store(false)
		case 1:
			l.c.NewMaster()
		case 2: // its session ends, and until it knows it can think it has a lock
			var id uint64
			l.must(l.c.State.View(func(v *meta.View) error { id = v.KeptBy(l.ino); return nil }))
			mu.Lock()
			if holder != nil {
				holder.waived = true
			}
			if id != 0 {
				l.c.Apply(meta.NewCommand("session-end", &meta.EndSession{ID: id}))
			}
			mu.Unlock()
		}
	}
	wg.Wait()
	if here.Load() == 0 || got.Load() == here.Load() {
		t.Errorf("of %d locks %d were given by the clients: this doesn't test both ways", got.Load(), here.Load())
	}
	t.Logf("%d locks, %d of them given by the clients", got.Load(), here.Load())
	for _, p := range l.c.Check() {
		t.Error(p)
	}
}
