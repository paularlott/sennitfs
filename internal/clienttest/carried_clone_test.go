package clienttest

import (
	"bytes"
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
