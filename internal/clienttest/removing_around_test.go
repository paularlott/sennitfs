package clienttest

import (
	"fmt"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// A program that removes one file in each of many folders, and then the next in
// each, comes back to a folder only after a while. It is held all the same, so
// that not every file is asked for by itself.
func TestHoldRemoveAround(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.s3, "d")
	const files = 6
	for n := range files {
		_, err := r.s3.Make(r.Context(), &meta.Make{Parent: d, Name: fmt.Sprint(n), Kind: meta.File, Mode: 0644})
		r.must(err)
	}
	for n := range files {
		r.must(r.a.remove(t.Context(), d, fmt.Sprint(n), false))
		time.Sleep(1300 * time.Millisecond)
	}
	if n := r.a.soon.Load(); n < files-3 {
		t.Errorf("only %d of %d were removed here first", n, files)
	}
	r.must(r.a.SettleDir(r.Context(), d))
	for n := range files {
		r.gone(r.s3, d, fmt.Sprint(n))
	}
}
