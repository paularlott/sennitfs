package clienttest

import (
	"bytes"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/tree"
)

// Only writing starts the time anew: not reading, copying, renaming or giving to
// others, nor what the masters do to tidy up.
func TestWhenWritten(t *testing.T) {
	c, b := layered(t, "aged", lcs)
	cl := c.Client("aged")
	ctx := t.Context()
	at := func() (l []int64) {
		c.State.View(func(v *meta.View) error {
			for _, x := range v.Chunks(nil, 100) {
				for _, u := range x.Uses {
					l = append(l, u.At)
				}
			}
			return nil
		})
		return l
	}
	newest := func() (n int64) {
		for _, x := range at() {
			n = max(n, x)
		}
		return n
	}
	dir, err := cl.Make(ctx, &meta.Make{Parent: b.Root, Name: "d", Kind: meta.Dir, Mode: 0755})
	if err != nil {
		t.Fatal(err)
	}
	f, err := cl.Make(ctx, &meta.Make{Parent: dir.Ino, Name: "f", Kind: meta.File, Mode: 0644})
	if err != nil {
		t.Fatal(err)
	}
	write := func(off int64, n int, with byte) {
		t.Helper()
		if _, err := cl.WriteAt(ctx, f.Ino, []client.Span{{Off: off, Data: bytes.Repeat([]byte{with}, n)}}, time.Now().UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	write(0, 2*lcs, 'a')
	first := newest()
	if first < time.Now().Unix()-60 {
		t.Fatal("written at", first)
	}
	time.Sleep(1100 * time.Millisecond)

	if _, _, err := cl.ReadAt(ctx, f.Ino, make([]byte, lcs), 0); err != nil {
		t.Fatal(err)
	}
	mode := uint32(0600)
	if _, err := cl.SetAttr(ctx, &meta.SetAttr{Ino: f.Ino, Attrs: meta.Attrs{Mode: &mode}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.Copy(ctx, cl, b.Name+"/d", b.Name+"/e", tree.Options{}); err != nil {
		t.Fatal(err)
	}
	if n := newest(); n != first {
		t.Errorf("reading, a new mode or a copy count as writing: %d s later", n-first)
	}
	// In another bucket too the copy is as old as the first.
	if _, err := cl.CreateBucket(ctx, &meta.CreateBucket{Name: "other", Copies: b.Copies, ChunkSize: lcs}); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.Copy(ctx, cl, b.Name+"/d", "other/d", tree.Options{}); err != nil {
		t.Fatal(err)
	}
	if n := newest(); n != first || len(at()) != 2 {
		t.Errorf("a copy to another bucket: %d s later, %v", n-first, at())
	}

	write(0, lcs, 'a') // the same content again
	if n := newest(); n <= first {
		t.Error("writing the same again doesn't count")
	}
}
