package clienttest

import (
	"bytes"
	"io"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// S3 servers don't remember files. To read a large one they ask where many chunks
// are at once, not for each, and see when it changes meanwhile.
func TestReaderAsksForMany(t *testing.T) {
	c, b := layered(t, "large", lcs)
	cl := c.Client("s3")
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File, Mode: 0640})
	if err != nil {
		t.Fatal(err)
	}
	data := random(300*lcs + 1234)
	if i, err = cl.WriteAt(t.Context(), i.Ino, []client.Span{{Data: slices.Clone(data)}}, 0); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int64
	c.Fail = func(what string) error {
		if len(what) > 6 && what[:6] == "query:" {
			asked.Add(1)
		}
		return nil
	}
	for _, x := range []struct{ off, n, most int }{{0, len(data), 2}, {5, 1, 1}, {lcs - 1, 2, 1}, {100*lcs + 7, 150 * lcs, 1}, {len(data) - 1, 1, 1}, {7, 0, 1}} {
		asked.Store(0)
		r := cl.Reader(t.Context(), i, int64(x.off), int64(x.n))
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || !bytes.Equal(got, data[x.off:x.off+x.n]) {
			t.Fatalf("%+v: %d bytes, %v", x, len(got), err)
		}
		if n := asked.Load(); n > int64(x.most) {
			t.Errorf("%+v: asked %d times", x, n)
		}
	}
	if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Off: 5 * lcs, Data: random(lcs)}}, 0); err != nil {
		t.Fatal(err)
	}
	r := cl.Reader(t.Context(), i, 0, int64(len(data)))
	defer r.Close()
	if _, err := io.ReadAll(r); meta.CodeOf(err) != meta.Changed {
		t.Error("read a file that was changed since:", err)
	}
}

// A new file written in small steps has the content of them, later ones on top.
func TestDraftInSteps(t *testing.T) {
	r := newRules(t)
	dir := r.mkdir(r.a.Client, "d")
	r.fill(dir, "x")
	type saved struct {
		i     *meta.Inode
		model []byte
	}
	var all []saved // read when all are made, as another who reads one ends the drafts
	for round := range 26 {
		name := "f" + string(rune('a'+round))
		r.a.Lookup(t.Context(), dir, name) // as the kernel does
		i := r.a.Draft(&meta.Make{Parent: dir, Name: name, Kind: meta.File, Mode: 0644})
		if i == nil {
			t.Fatal("not a draft")
		}
		var model []byte
		var spans []client.Span
		for range 1 + rand.IntN(40) {
			off, data := rand.IntN(3*lcs), random(1+rand.IntN(lcs))
			if rand.IntN(2) == 0 {
				off = len(model) // goes on
			}
			if n := off + len(data); n > len(model) {
				model = append(model, make([]byte, n-len(model))...)
			}
			copy(model[off:], data)
			spans = append(spans, client.Span{Off: int64(off), Data: slices.Clone(data)})
		}
		before := make([][]byte, len(spans))
		for n, s := range spans {
			before[n] = slices.Clone(s.Data)
		}
		now, err := r.a.SaveDraft(t.Context(), i.Ino, spans, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, saved{now, model})
		for n, s := range spans {
			if !bytes.Equal(before[n], s.Data) {
				t.Fatal("what was given was changed")
			}
		}
	}
	for n, x := range all {
		if got := content(t, r.s3, x.i); !bytes.Equal(got, x.model) {
			t.Fatalf("file %d: %d bytes differ from %d", n, len(got), len(x.model))
		}
	}
}
