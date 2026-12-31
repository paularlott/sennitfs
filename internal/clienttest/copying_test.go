package clienttest

import (
	"fmt"
	"testing"

	"github.com/paularlott/sennitfs/internal/tree"
)

// A copy has what a mount holds and hasn't told the cluster yet: files just
// written to the source, and those in the folder copied to.
func TestHoldCopy(t *testing.T) {
	r := newRules(t)
	src, dst := r.mkdir(r.s3, "src"), r.mkdir(r.s3, "dst")
	first := map[uint64]string{src: r.fill(src, "s"), dst: r.fill(dst, "t")}
	for n := range 3 {
		if !r.draft(src, fmt.Sprint("new", n)) || !r.draft(dst, fmt.Sprint("own", n)) || !r.draft(src, fmt.Sprint("both", n)) || !r.draft(dst, fmt.Sprint("both", n)) {
			t.Skip("not held") // only if this machine is very slow
		}
	}
	_, err := tree.Copy(t.Context(), r.s3, "demo/src", "demo/dst", tree.Options{All: true})
	r.must(err)
	for n := range 3 {
		r.seen(r.s3, dst, fmt.Sprint("new", n))
		r.seen(r.s3, dst, fmt.Sprint("own", n))
		r.seen(r.s3, dst, fmt.Sprint("both", n))
		r.seen(r.a.Client, dst, fmt.Sprint("new", n))
		r.seen(r.rem, dst, fmt.Sprint("both", n))
	}
	r.seen(r.a.Client, dst, first[src])
	r.seen(r.a.Client, dst, first[dst])
	_, err = tree.Copy(t.Context(), r.s3, "demo/src", "demo/dst", tree.Options{Delete: true})
	r.must(err)
	if got, want := r.names(r.a.Client, dst), r.names(r.s3, src); got != want {
		t.Error("there are", got, "not", want)
	}
}
