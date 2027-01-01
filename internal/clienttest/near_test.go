package clienttest

import (
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// Where small files are is asked for with others in the folder, and is never
// used once another client changed them.
func TestNear(t *testing.T) {
	c, err := New(t.TempDir(), 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	w, r := c.Client("writer"), c.remembering("reader", 100_000)
	defer w.Close()
	defer r.Close()
	ctx := t.Context()
	b, err := w.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	const files = 40
	var inos [files]uint64
	var is [files]atomic.Int64 // what each file is known to have, at least
	put := func(n int, v int64) {
		s := fmt.Sprintf("%02d %08d", n, v)
		if _, err := w.WriteAt(ctx, inos[n], []client.Span{{Data: []byte(s)}}, v); err != nil {
			t.Error(err)
		}
		c.Heard()
		is[n].Store(v)
	}
	for n := range inos {
		i, err := w.Make(ctx, &meta.Make{Parent: b.Root, Name: fmt.Sprint("f", n), Kind: meta.File, Mode: 0644})
		if err != nil {
			t.Fatal(err)
		}
		inos[n] = i.Ino
		put(n, 1)
	}
	read := func(n int) {
		least := is[n].Load()
		i, err := r.Lookup(ctx, b.Root, fmt.Sprint("f", n))
		if err != nil {
			t.Error(err)
			return
		}
		buf := make([]byte, 64)
		k, _, err := r.ReadAt(ctx, i.Ino, buf, 0)
		var file int
		var v int64
		if err != nil && err != io.EOF {
			t.Error(err)
		} else if _, err := fmt.Sscanf(string(buf[:k]), "%d %d", &file, &v); err != nil || file != n || v < least {
			t.Errorf("file %d has %q, and had %d before", n, buf[:k], least)
		}
	}
	var pieces atomic.Int64
	c.Fail = func(what string) error {
		if what == "query:pieces" {
			pieces.Add(1)
		}
		return nil
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) { // until the lease is there
		if _, err := r.ReadDir(ctx, b.Root, "", 1000); err != nil {
			t.Fatal(err)
		}
		if i := r.Remembered(inos[0]); i != nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("nothing is remembered")
		}
	}
	for _, n := range rand.Perm(files) {
		read(n)
	}
	if n := pieces.Load(); n > 6 {
		t.Errorf("asked %d times where %d files are", n, files)
	}
	for _, n := range rand.Perm(files) { // each changed while the reader knows where it was
		put(n, 2)
		read(n)
	}
	var wg sync.WaitGroup
	stop := time.Now().Add(3 * time.Second)
	for g := range 4 {
		wg.Go(func() {
			for v := int64(3); time.Now().Before(stop); v++ {
				put(rand.IntN(files/4)*4+g, v*10)
			}
		})
		wg.Go(func() {
			for time.Now().Before(stop) {
				read(rand.IntN(files))
			}
		})
	}
	wg.Wait()
	// One that moved to another folder, or is gone, isn't in an answer.
	d, err := w.Make(ctx, &meta.Make{Parent: b.Root, Name: "d", Kind: meta.Dir, Mode: 0755})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Rename(ctx, &meta.Rename{FromParent: b.Root, FromName: "f1", ToParent: d.Ino, ToName: "f1"}); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove(ctx, b.Root, "f2", false); err != nil {
		t.Fatal(err)
	}
	var a meta.PiecesReply
	if err := w.Query(ctx, "pieces", &meta.QPieces{Ino: inos[0], Count: 1, Also: []uint64{inos[1], inos[2], inos[3], 12345}}, &a); err != nil {
		t.Fatal(err)
	}
	if len(a.Also) != 1 || a.Also[0].Inode.Ino != inos[3] || !slices.ContainsFunc(a.Also[0].Places, func(p meta.Place) bool { return len(p.Copies) == 2 }) {
		t.Errorf("%+v", a.Also)
	}
}
