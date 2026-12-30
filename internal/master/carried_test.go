package master_test

import (
	"bytes"
	"testing"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

// TestCarry: the masters take a small change if they are on enough machines, up
// to a limit. It outlasts the active one, and chunk servers have it soon.
func TestCarry(t *testing.T) {
	t.Parallel()
	l := newLab(t, 3, 2)
	l.carry = 20 << 10
	for i := range l.masters {
		l.stop(i)
	}
	for i := range l.masters {
		l.start(i)
	}
	c := l.client("gateway")
	// All masters of the test are on this machine, so not enough for 2 copies.
	inos := map[string]uint64{}
	for name, copies := range map[string]int{"one": 1, "two": 2} {
		b, err := c.CreateBucket(t.Context(), &meta.CreateBucket{Name: name, Copies: copies})
		if err != nil {
			t.Fatal(err)
		}
		i, err := c.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File, Mode: 0644})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.WriteAt(t.Context(), i.Ino, []client.Span{{Data: make([]byte, 100<<10)}}, 1); err != nil {
			t.Fatal(err)
		}
		inos[name] = i.Ino
	}
	// where says how many of a file's layers the masters have, and how many
	// chunk servers.
	where := func(name string) (masters, servers int) {
		var r meta.PiecesReply
		if err := c.Query(t.Context(), "pieces", &meta.QPieces{Ino: inos[name], Count: 1}, &r); err != nil {
			t.Fatal(err)
		}
		for _, l := range r.Places[0].Layers {
			if len(l) == 0 {
				t.Errorf("%s: a layer is nowhere", name)
			}
			for _, x := range l {
				if x.Carrier() != 0 {
					masters++
				} else {
					servers++
				}
			}
		}
		return
	}
	want := map[string][]byte{"one": make([]byte, 100<<10), "two": make([]byte, 100<<10)}
	for n := range 3 {
		for name := range inos { // each its own content, as chunks are shared
			d := bytes.Repeat([]byte(name), 9<<10)[n : 8<<10+n]
			d[0] = byte(n)
			copy(want[name][n*20<<10:], d)
			if _, err := c.WriteAt(t.Context(), inos[name], []client.Span{{Off: int64(n * 20 << 10), Data: d}}, 2); err != nil {
				t.Fatal(err)
			}
		}
	}
	if m, s := where("one"); m != 2 || s != 1 { // the third is over the limit
		t.Errorf("the masters have %d layers, and chunk servers %d", m, s)
	}
	if m, s := where("two"); m != 0 || s != 6 {
		t.Errorf("with 2 copies the masters have %d layers, and chunk servers %d copies", m, s)
	}
	same := func(when string) {
		t.Helper()
		for name, ino := range inos {
			p := make([]byte, len(want[name]))
			x := l.client("another " + when)
			if _, _, err := x.ReadAt(t.Context(), ino, p, 0); err != nil && err.Error() != "EOF" || !bytes.Equal(p, want[name]) {
				t.Errorf("%s, %s: the content is wrong: %v", when, name, err)
			}
		}
	}
	same("at once")
	for i, m := range l.masters {
		if m.Chosen() {
			l.stop(i)
			break
		}
	}
	same("with another master")
	l.wait("chunk servers to have it all", func() bool { m, s := where("one"); return m == 0 && s == 3 })
	same("later")
}
