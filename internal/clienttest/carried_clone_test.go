package clienttest

import (
	"bytes"
	"sync/atomic"
	"testing"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/tree"
)

// A folder cloned as a whole can have files with changes that only the masters
// have. The clone keeps them, whatever happens to the file it came from before
// the folder is filled and after.
func TestCarriedClone(t *testing.T) {
	c, i, _ := carrying(t, 2)
	cl := c.Client("cloner")
	defer cl.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mk := func(parent uint64, name string, k meta.Kind) *meta.Inode {
		x, err := cl.Make(t.Context(), &meta.Make{Parent: parent, Name: name, Kind: k, Mode: 0755})
		must(err)
		return x
	}
	src := mk(i.Parent, "src", meta.Dir)
	f := mk(src.Ino, "db", meta.File)
	data := random(lcs)
	_, err := cl.WriteAt(t.Context(), f.Ino, []client.Span{{Data: data}}, 1)
	must(err)
	n := puts(c)
	change := func(off int) {
		b := random(4096)
		_, err := cl.WriteAt(t.Context(), f.Ino, []client.Span{{Off: int64(off), Data: b}}, 2)
		must(err)
		copy(data[off:], b)
	}
	change(8192)
	if n.Load() != 0 {
		t.Fatal("it went to chunk servers")
	}
	then := bytes.Clone(data)
	res, err := tree.Copy(t.Context(), cl, "carry/src", "carry/dst", tree.Options{})
	must(err)
	if !res.Whole {
		t.Fatal("not as a whole")
	}
	check := func(when string) {
		t.Helper()
		other := c.Client("reader") // remembers nothing
		defer other.Close()
		d, err := other.Lookup(t.Context(), i.Parent, "dst")
		must(err)
		g, err := other.Lookup(t.Context(), d.Ino, "db")
		must(err)
		for _, x := range []struct {
			ino  uint64
			want []byte
		}{{g.Ino, then}, {f.Ino, data}} {
			got := make([]byte, lcs)
			if n, _, err := other.ReadAt(t.Context(), x.ino, got, 0); n != lcs || !bytes.Equal(got, x.want) {
				t.Fatalf("%s: %d bytes of file %d, equal %v: %v", when, n, x.ino, bytes.Equal(got, x.want), err)
			}
		}
		if p := c.Check(); len(p) > 0 {
			t.Fatal(when, p)
		}
	}
	change(8192) // over the one the clone has
	change(0)
	check("changed after it was cloned")
	must(cl.Remove(t.Context(), src.Ino, "db", false))
	data = nil
	d, err := cl.Lookup(t.Context(), i.Parent, "dst")
	must(err)
	g, err := cl.Lookup(t.Context(), d.Ino, "db")
	must(err)
	got := make([]byte, lcs)
	if n, _, err := cl.ReadAt(t.Context(), g.Ino, got, 0); n != lcs || !bytes.Equal(got, then) {
		t.Fatal("the clone after its source was removed:", n, err)
	}
	if p := c.Check(); len(p) > 0 {
		t.Fatal(p)
	}
}

// What a reader was about to get from the masters can be folded, or replaced,
// before it asks for it. It then looks again where the content is.
func TestCarriedGoneMeanwhile(t *testing.T) {
	c, i, want := carrying(t, 2)
	w := c.Client("writer")
	defer w.Close()
	write := func(b []byte) {
		if _, err := w.WriteAt(t.Context(), i.Ino, []client.Span{{Data: b}}, 2); err != nil {
			t.Error(err)
		}
	}
	d := random(4096)
	write(d)
	copy(want, d)
	left, asked := atomic.Int64{}, atomic.Int64{}
	left.Store(3)
	now := make([]byte, lcs)
	copy(now, want)
	c.hook(func(what string) error {
		if what != "query:carried" {
			return nil
		}
		asked.Add(1)
		if left.Add(-1) >= 0 {
			b := random(4096)
			copy(now, b)
			write(b) // the one asked for has no use any more
		}
		return nil
	})
	r := c.Client("reader")
	defer r.Close()
	got := make([]byte, lcs)
	n, _, err := r.ReadAt(t.Context(), i.Ino, got, 0)
	if n != lcs || !bytes.Equal(got, now) {
		t.Errorf("%d bytes, the newest: %v, %v", n, bytes.Equal(got, now), err)
	}
	if asked.Load() < 4 {
		t.Errorf("the masters were asked only %d times", asked.Load())
	}
	c.hook(func(string) error { return nil })
	sound(t, c.Cluster)
}
