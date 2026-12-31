package nfs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/meta"
)

const (
	plenty = iota
	tight
	full
)

func (x *journalTest) room() *atomic.Int32 {
	var now atomic.Int32
	x.c.Room = func() (bool, error) {
		if now.Load() == full {
			return true, &meta.Error{Code: meta.Full}
		}
		return now.Load() == tight, nil
	}
	x.c.Fail = func(what string) error {
		if now.Load() == full && strings.HasPrefix(what, "put:") {
			return &meta.Error{Code: meta.Full}
		}
		return nil
	}
	return &now
}

func (m *machine) try(ctx context.Context, ino uint64, off int64, b []byte) error {
	_, _, err := m.s.write(ctx, &gonfs.WriteRequest{Cred: &gonfs.Cred{Known: true}, Ino: ino, Off: uint64(off), Data: b, Epoch: m.s.currentEpoch()})
	return err
}

// Without room a write is refused before it is taken. What was taken before stays
// and is saved once there is room, and so is what the kernel writes for mapped
// memory, which is never refused.
func TestFull(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a := x.machine("a")
	room := x.room()
	old := bytes.Repeat([]byte("a"), 100_000)
	x.ok(a.write(x.ino, 0, old))
	x.ok(a.sync(x.ino))

	x.ok(a.write(x.ino, 0, []byte("one"))) // nobody knew yet
	room.Store(full)
	if err := a.s.flushFile(x.ino); codeOf(err) != gonfs.NFSStatusNoSPC {
		t.Fatal("saved without room:", err)
	}
	if err := a.try(a.ctx, x.ino, 10, []byte("two")); codeOf(err) != gonfs.NFSStatusNoSPC {
		t.Fatal("taken without room:", err)
	}
	x.ok(a.try(context.WithValue(a.ctx, mappedKey{}, true), x.ino, 20, []byte("three")))
	want := append([]byte("one"), old[3:]...)
	copy(want[20:], "three")
	b := make([]byte, len(old))
	if n, _, _, err := a.b.Read(a.ctx, &gonfs.Cred{Known: true}, x.ino, b, 0); err != nil && err != io.EOF || !bytes.Equal(b[:n], want) {
		t.Fatal("reads", n, err)
	}

	room.Store(plenty)
	a.c.Forget()
	x.ok(a.s.flushFile(x.ino))
	if n, _, err := a.c.ReadAt(a.ctx, x.ino, b, 0); err != nil && err != io.EOF || !bytes.Equal(b[:n], want) {
		t.Fatal("saved something else", n, err)
	}
	x.ok(a.write(x.ino, 0, []byte("again")))
	x.ok(a.sync(x.ino))
}

func TestFits(t *testing.T) {
	for _, x := range []struct {
		free []uint64
		n    uint64
		want uint64
	}{
		{nil, 2, 0},
		{[]uint64{90, 90, 90}, 3, 90},
		{[]uint64{90, 90, 90}, 2, 135},
		{[]uint64{10, 90, 90}, 3, 10},
		{[]uint64{10, 10, 90}, 2, 20},
		{[]uint64{10, 90, 90}, 2, 95},
		{[]uint64{0, 0, 90}, 2, 0},
		{[]uint64{50}, 2, 50}, // copies share the machines there are
	} {
		m := map[string]uint64{}
		for i, f := range x.free {
			m[string(rune('a'+i))] = f
		}
		if got := fits(m, x.n); got != x.want {
			t.Errorf("%v in %d copies: %d, not %d", x.free, x.n, got, x.want)
		}
	}
}

// A lock can be given back without room to save what was written under it. Its
// owner can take it again, and others get it only when they can see what he wrote.
func TestUnlockWithoutRoom(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a, b := x.machine("a"), x.machine("b")
	room := x.room()
	one, two := gonfs.LockOwner{Client: "a", Owner: "1"}, gonfs.LockOwner{Client: "b", Owner: "1"}
	r := gonfs.LockRange{Start: 100, End: 200, Exclusive: true}
	take := func(m *machine, o gonfs.LockOwner) bool {
		var c *gonfs.LockConflict
		x.ok(m.again(func() (err error) { c, err = m.l.Lock(o, name(x.ino), r); return err }))
		return c == nil
	}
	for round := range 3 {
		if !take(a, one) {
			t.Fatal("not given")
		}
		x.ok(a.write(x.ino, 0, []byte{byte('a' + round)}))
		room.Store(full)
		x.ok(a.l.Unlock(one, name(x.ino), r))
		// He may be told only that it takes too long.
		if c, err := b.l.Lock(two, name(x.ino), r); err == nil && c == nil {
			t.Fatal("given to another, who can't see what was written")
		}
		if round == 1 { // it is his again, and not to be given back behind his back
			if !take(a, one) {
				t.Fatal("not given to its owner")
			}
		}
		room.Store(plenty)
		a.c.Forget()
		time.Sleep(600 * time.Millisecond)
		a.l.againLate()
		if round == 1 {
			if take(b, two) {
				t.Fatal("a lock was given back that was taken again")
			}
			x.ok(a.l.Unlock(one, name(x.ino), r))
		}
		for n := 0; !take(b, two); n++ {
			if n > 100 {
				t.Fatal("never given back")
			}
			time.Sleep(50 * time.Millisecond)
		}
		got, err := b.read(x.ino, 0, 1)
		if x.ok(err); got[0] != byte('a'+round) {
			t.Fatalf("round %d: reads %q", round, got)
		}
		x.ok(b.l.Unlock(two, name(x.ino), r))
	}
}

func TestLateLocks(t *testing.T) {
	o := gonfs.LockOwner{Client: "a", Owner: "1"}
	l := lateLock{o, "7", gonfs.LockRange{Start: 10, End: 20}}
	for _, x := range []struct {
		o          gonfs.LockOwner
		path       string
		start, end uint64
		want       string
	}{
		{o, "7", 0, 10, "[10 20]"}, {o, "7", 20, 30, "[10 20]"}, {o, "7", 10, 20, ""}, {o, "7", 0, 100, ""},
		{o, "7", 12, 14, "[10 12][14 20]"}, {o, "7", 5, 12, "[12 20]"}, {o, "7", 15, 25, "[10 15]"},
		{o, "8", 0, 100, "[10 20]"}, {gonfs.LockOwner{Client: "a", Owner: "2"}, "7", 0, 100, "[10 20]"},
	} {
		got := ""
		for _, k := range l.without(x.o, x.path, gonfs.LockRange{Start: x.start, End: x.end}) {
			got += fmt.Sprint([]uint64{k.r.Start, k.r.End})
		}
		if got != x.want {
			t.Errorf("%+v leaves %s", x, got)
		}
	}
}

// A chunk server that has no room for a journal's next change refuses it. The file
// is saved then. Only if that can't be done either the program is told, and all
// that it was told is safe is still there for others, also when its machine is
// gone.
func TestJournalWithoutRoom(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a, b := x.machine("a"), x.machine("b")
	var journals, chunks atomic.Bool
	x.c.Fail = func(what string) error {
		if journals.Load() && strings.HasPrefix(what, "journal:") || chunks.Load() && strings.HasPrefix(what, "put:") {
			return &meta.Error{Code: meta.Full}
		}
		return nil
	}
	want := x.steps(a)
	journals.Store(true)
	x.ok(a.write(x.ino, 0, []byte("saved")))
	x.ok(a.sync(x.ino))
	x.has(b, grown(want, 0, []byte("saved")))

	journals.Store(false)
	time.Sleep(200 * time.Millisecond) // before it gets the next
	want = x.steps(a)
	journals.Store(true)
	chunks.Store(true)
	x.ok(a.write(x.ino, 0, []byte("refused")))
	if err := a.sync(x.ino); codeOf(err) != gonfs.NFSStatusNoSPC {
		t.Fatal("made safe without room:", err)
	}
	a.kill()
	chunks.Store(false)
	x.has(b, want)
}
