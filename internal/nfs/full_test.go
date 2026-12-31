package nfs

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"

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
