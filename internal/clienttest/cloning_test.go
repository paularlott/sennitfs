package clienttest

import (
	"fmt"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/tree"
)

// A folder cloned as a whole has what mounts hold in it, and further down, and
// haven't told the cluster yet. What is made in it later isn't in the clone.
func TestHoldClone(t *testing.T) {
	r := newRules(t)
	src, dst := r.mkdir(r.s3, "src"), r.mkdir(r.s3, "dst")
	i, err := r.s3.Make(t.Context(), &meta.Make{Parent: src, Name: "sub", Kind: meta.Dir, Mode: 0755})
	r.must(err)
	sub := i.Ino
	first := r.fill(sub, "s")
	r.names(r.a.Client, dst) // it knows that this is empty
	for n := range 3 {
		if !r.draft(sub, fmt.Sprint("new", n)) {
			t.Skip("not held") // only if this machine is very slow
		}
	}
	res, err := tree.Copy(t.Context(), r.s3, "demo/src", "demo/dst", tree.Options{})
	r.must(err)
	if !res.Whole {
		t.Fatal("not as a whole")
	}
	for n := range 3 {
		if name := fmt.Sprint("later", n); !r.draft(sub, name) { // it had to give the folder back
			_, err := r.a.Make(t.Context(), &meta.Make{Parent: sub, Name: name, Kind: meta.File, Mode: 0644})
			r.must(err)
		}
	}
	i, err = r.a.Lookup(t.Context(), dst, "sub")
	r.must(err)
	for n := range 3 {
		r.seen(r.s3, i.Ino, fmt.Sprint("new", n))
		r.seen(r.a.Client, i.Ino, fmt.Sprint("new", n))
		if _, err := r.rem.Lookup(t.Context(), i.Ino, fmt.Sprint("later", n)); meta.CodeOf(err) != meta.NoEntry {
			t.Error("made after it was cloned, and in the clone:", err)
		}
		_, err := r.rem.Lookup(t.Context(), sub, fmt.Sprint("later", n))
		r.must(err)
	}
	r.seen(r.rem, i.Ino, first)
	r.must(r.s3.Do(t.Context(), "inos", &meta.Inos{Count: 1}, nil))
	if p := r.c.Check(); len(p) > 0 {
		t.Error(p)
	}
}
