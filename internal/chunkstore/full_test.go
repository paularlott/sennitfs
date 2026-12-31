package chunkstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
)

// noRoom is a disk that is full when it is told to be.
type noRoom struct {
	vfs.FS
	full atomic.Bool
}

func (n *noRoom) Create(name string, c vfs.DiskWriteCategory) (vfs.File, error) {
	if n.full.Load() {
		return nil, &os.PathError{Op: "create", Path: name, Err: syscall.ENOSPC}
	}
	return n.FS.Create(name, c)
}

func soon(t testing.TB, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal(what, "hangs")
	}
}

// Without a byte left for the index, what is there can be read, nothing hangs,
// packs with nothing in them go, and all is there after the end of the process,
// whatever way that comes.
func TestIndexWithoutRoom(t *testing.T) {
	disk := &noRoom{FS: vfs.Default}
	o := options()
	o.files = disk
	dir := t.TempDir()
	s := open(t, dir, o)
	m, data := model{}, map[Hash][]byte{}
	var first []Hash
	add := func(n int) {
		for range n {
			b, h := random(5000)
			st, err := putEither(s, h, b)
			check(t, err)
			m[h], data[h] = map[Stamp]bool{st: true}, b
			first = append(first, h)
		}
	}
	del := func(l []Hash) {
		for _, h := range l {
			for st := range m[h] {
				check(t, s.Delete(h, st))
			}
			delete(m, h)
		}
	}
	add(60)
	check(t, s.db.Flush())
	add(200) // not in the index on the disk
	old := first
	del(old[:180])
	disk.full.Store(true)
	packs := len(s.packs)
	soon(t, "reclaiming", func() { check(t, s.Reclaim(context.Background())) })
	if !s.files.Waiting() || len(s.packs) >= packs {
		t.Fatalf("waiting %v, %d packs of %d left", s.files.Waiting(), len(s.packs), packs)
	}
	packs = len(s.packs)
	soon(t, "storing", func() {
		b, h := random(100)
		if _, err := s.Put(h, b); !errors.Is(err, ErrFull) {
			t.Error("stored:", err)
		}
		if err := s.Room(1); !errors.Is(err, ErrFull) {
			t.Error("there is room:", err)
		}
		for st := range m[old[200]] {
			if err := s.Delete(old[200], st); !errors.Is(err, ErrFull) {
				t.Error("deleted:", err)
			}
		}
	})
	m.same(t, s, data)

	killed := t.TempDir()
	check(t, os.CopyFS(killed, os.DirFS(dir)))
	o.files = nil
	k := open(t, killed, o)
	m.same(t, k, data)
	check(t, k.Close())

	disk.full.Store(false)
	for s.files.Waiting() {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(600 * time.Millisecond) // how long what is known of free space counts
	add(50)
	check(t, s.Reclaim(context.Background()))
	m.same(t, s, data)
	disk.full.Store(true)
	add(20)
	soon(t, "closing", func() { s.Close() })
	killed = t.TempDir()
	check(t, os.CopyFS(killed, os.DirFS(dir)))
	k = open(t, killed, o)
	m.same(t, k, data)
	check(t, k.Close())
	// The index closes by itself once there is room. Until then nobody else can open it.
	if again, err := Open(dir, o); err == nil {
		again.Close()
		t.Fatal("opened while it is still being closed")
	}
	disk.full.Store(false)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		again, err := Open(dir, o)
		if err == nil {
			m.same(t, again.(*store), data)
			check(t, again.Close())
			return
		}
		if time.Now().After(end) {
			t.Fatal("it never closed:", err)
		}
	}
}

// What is deleted comes back also from the pack that is written to, which on a
// full disk never fills, and from packs that have only a little of it.
func TestFullComesBack(t *testing.T) {
	o := options()
	o.PackSize = 0
	o.Limit = 20 << 20
	s := open(t, t.TempDir(), o)
	type one struct {
		h  Hash
		st Stamp
	}
	// Compacting stops when there is a little room, and goes on when that is used.
	fill := func() (l []one) {
		for last := -1; last < len(l); {
			last = len(l)
			check(t, s.Reclaim(context.Background()))
			time.Sleep(600 * time.Millisecond) // how long what is known of free space counts
			for {
				b, h := random(100_000)
				st, err := s.Put(h, b)
				if errors.Is(err, ErrFull) {
					break
				}
				check(t, err)
				l = append(l, one{h, st})
			}
		}
		return l
	}
	l := fill()
	first := len(l)
	for round := range 8 {
		u, _ := s.Usage()
		if u.Free > 400_000 { // a fiftieth
			t.Fatalf("round %d: full, and yet it says %+v", round, u)
		}
		// The last ones, and then one here and there.
		var gone, kept []one
		for i, x := range l {
			if round%2 == 0 && i >= len(l)-6 || round%2 == 1 && i%10 == round {
				gone = append(gone, x)
			} else {
				kept = append(kept, x)
			}
		}
		for _, x := range gone {
			check(t, s.Delete(x.h, x.st))
		}
		u, _ = s.Usage()
		more := fill()
		l = append(kept, more...)
		// What a pack has less of than a twentieth stays lost, and no more than that.
		if len(more) == 0 || len(l) < first*9/10 {
			t.Errorf("round %d: %d deleted, and only %d could be stored, which makes %d of %d: %+v", round, len(gone), len(more), len(l), first, u)
		}
	}
	for _, x := range l {
		wantGet(t, s, x.h, nil)
	}
}

// The reserve is there for deleting, and is made again.
func TestStoreReserve(t *testing.T) {
	o := options()
	o.MinFree = 8 << 20
	dir := t.TempDir()
	s := open(t, dir, o)
	path := filepath.Join(dir, "reserve")
	check(t, s.Reclaim(context.Background()))
	if fi, err := os.Stat(path); err != nil || fi.Size() != 1<<20 {
		t.Fatal(fi, err)
	}
	if !s.reserve.Release() {
		t.Fatal("not released")
	}
	check(t, s.Reclaim(context.Background()))
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestSizes(t *testing.T) {
	dir := t.TempDir()
	total, _, err := diskSpace(dir)
	check(t, err)
	for _, o := range []Options{{}, {MinFree: 100 << 20}, {Limit: 1 << 30}} {
		given := o
		check(t, o.sizes(dir))
		if given.MinFree == 0 && (o.MinFree < total/50 && o.MinFree != 1<<30 || o.MinFree > max(256<<20, total/50)) {
			t.Errorf("%+v", o)
		}
		if o.PackSize < 8<<20 || o.PackSize > 512<<20 || o.Limit > 0 && o.PackSize > int64(o.Limit/10) {
			t.Errorf("%+v", o)
		}
	}
}
