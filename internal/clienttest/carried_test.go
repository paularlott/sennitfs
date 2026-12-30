package clienttest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

// hooked is a cluster whose Fail can be changed while it is in use.
type hooked struct {
	*Cluster
	on atomic.Pointer[func(string) error]
}

func (c *hooked) hook(f func(string) error) { c.on.Store(&f) }

// carrying is a cluster whose masters take small changes, with a file of one
// large piece in a bucket.
func carrying(t *testing.T, copies int) (*hooked, *meta.Inode, []byte) {
	t.Helper()
	x, b := layered(t, "carry", lcs)
	c := &hooked{Cluster: x}
	x.Fail = func(what string) error {
		if f := c.on.Load(); f != nil {
			return (*f)(what)
		}
		return nil
	}
	c.CarryOn.Store(2)
	if copies != b.Copies {
		var err error
		if b, err = c.Client("admin").CreateBucket(t.Context(), &meta.CreateBucket{Name: "more", Copies: copies, ChunkSize: lcs}); err != nil {
			t.Fatal(err)
		}
	}
	cl := c.Client("maker")
	t.Cleanup(func() { cl.Close() })
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "db", Kind: meta.File, Mode: 0644})
	if err != nil {
		t.Fatal(err)
	}
	data := random(lcs)
	if i, err = cl.WriteAt(t.Context(), i.Ino, []client.Span{{Data: data}}, 1); err != nil {
		t.Fatal(err)
	}
	return c, i, data
}

// puts counts chunks that are uploaded.
func puts(c *hooked) *atomic.Int64 {
	var n atomic.Int64
	c.hook(func(what string) error {
		if strings.HasPrefix(what, "put:") {
			n.Add(1)
		}
		return nil
	})
	return &n
}

// TestCarried: a small change is one request, which any client can read, with
// nothing on chunk servers. When it isn't used any more nothing is left of it.
func TestCarried(t *testing.T) {
	c, i, want := carrying(t, 2)
	n := puts(c)
	a, b := c.Client("a"), c.Client("b")
	defer a.Close()
	defer b.Close()
	for k := range 7 {
		d := random(4096)
		at := k * 9000
		copy(want[at:], d)
		if _, err := a.WriteAt(t.Context(), i.Ino, []client.Span{{Off: int64(at), Data: d}}, 2); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(content(t, b, latest(t, b, i)), want) {
			t.Fatal("another client reads something else")
		}
	}
	if n.Load() != 0 {
		t.Errorf("%d uploads", n.Load())
	}
	carried := func() (n uint64) {
		c.State.View(func(v *meta.View) error { n = v.Info().Carried; return nil })
		return n
	}
	if carried() != 7*4096 {
		t.Errorf("%d bytes are carried", carried())
	}
	sound(t, c.Cluster)
	copy(want, random(lcs))
	if _, err := a.WriteAt(t.Context(), i.Ino, []client.Span{{Data: want}}, 3); err != nil {
		t.Fatal(err)
	}
	if carried() != 0 || !bytes.Equal(content(t, b, latest(t, b, i)), want) {
		t.Errorf("%d bytes are still carried, or the content is wrong", carried())
	}
	sound(t, c.Cluster)
}

// TestCarriedTooFew: when the masters are on fewer machines than a write waits
// for, content goes to chunk servers first, also what has a record already but
// nobody has looked whether that is right.
func TestCarriedTooFew(t *testing.T) {
	c, i, _ := carrying(t, 3)
	a := c.Client("a")
	defer a.Close()
	d := random(4096)
	for k := range 2 {
		n := puts(c)
		if _, err := a.WriteAt(t.Context(), i.Ino, []client.Span{{Off: int64(k * 9000), Data: d}}, 2); err != nil {
			t.Fatal(err)
		}
		if k == 0 && n.Load() != 3 {
			t.Errorf("%d uploads", n.Load())
		}
	}
	c.State.View(func(v *meta.View) error {
		if v.Info().Carried != 0 {
			t.Error("carried on too few machines")
		}
		return nil
	})
	x := meta.NewCommand("patch", &meta.Patch{Ino: i.Ino, Adds: []meta.Add{{Layer: meta.Layer{Len: 4096, Size: 4096, Hash: chunkstore.Sum(d)}}}})
	x.Carry, x.CarryOn = [][]byte{d}, 2
	if r, err := c.Apply(x); err != nil || meta.CodeOf(r.Err) != meta.NeedChunks {
		t.Errorf("a chunk with a record that nobody checked was taken: %v %v", err, r.Err)
	}
	sound(t, c.Cluster)
}

// TestCarriedOtherContent: what comes along is the chunk of its own hash, whatever
// the change says that it is.
func TestCarriedOtherContent(t *testing.T) {
	c, i, want := carrying(t, 2)
	d, other := random(4096), random(4096)
	for _, size := range []uint32{4096, 4000} {
		h := chunkstore.Sum(other)
		if size != 4096 {
			h = chunkstore.Sum(d)
		}
		x := meta.NewCommand("patch", &meta.Patch{Ino: i.Ino, Adds: []meta.Add{{Layer: meta.Layer{Len: size, Size: size, Hash: h}}}})
		x.Carry, x.CarryOn = [][]byte{d}, 2
		if r, err := c.Apply(x); err != nil || r.Err == nil {
			t.Errorf("it was taken: %v", err)
		}
	}
	cl := c.Client("a")
	defer cl.Close()
	if !bytes.Equal(content(t, cl, latest(t, cl, i)), want) {
		t.Error("the content changed")
	}
	sound(t, c.Cluster)
}

// TestCarriedPutDown: chunk servers get what is still used, and until enough of
// them have it the masters keep it.
func TestCarriedPutDown(t *testing.T) {
	c, i, want := carrying(t, 2)
	a, b := c.Client("a"), c.Client("b")
	defer a.Close()
	defer b.Close()
	d := random(4096)
	copy(want, d)
	if _, err := a.WriteAt(t.Context(), i.Ino, []client.Span{{Data: d}}, 2); err != nil {
		t.Fatal(err)
	}
	var old []meta.Hash
	c.State.View(func(v *meta.View) error { old = v.OldCarried(1<<62, 10); return nil })
	if len(old) != 1 || old[0] != chunkstore.Sum(d) {
		t.Fatalf("carried are %v", old)
	}
	for n, id := range []string{"", "s1", "s2"} {
		if id != "" {
			rc, err := c.PutChunk(t.Context(), meta.Address{ID: id}, chunkstore.Sum(d), d, nil)
			if err != nil {
				t.Fatal(err)
			}
			if r, err := c.Apply(meta.NewCommand("copies-add", &meta.AddCopies{Copies: []meta.Receipt{rc}})); err != nil || r.Err != nil {
				t.Fatal(err, r)
			}
		}
		if r, err := c.Apply(meta.NewCommand("carried-drop", &meta.DropCarried{Hashes: old})); err != nil || r.Err != nil {
			t.Fatal(err, r)
		}
		left := false
		c.State.View(func(v *meta.View) error { left = v.Content(old[0]) != nil; return nil })
		if left != (n < 2) {
			t.Errorf("with %d copies: the masters have it: %v", n, left)
		}
		sound(t, c.Cluster)
	}
	if !bytes.Equal(content(t, b, latest(t, b, i)), want) {
		t.Error("the content is wrong")
	}
}

// TestCarriedLostAnswers: small changes by several clients and programs, with
// answers lost and masters changing, and readers all along. Nothing that was
// acknowledged is lost, and nobody reads what never was.
func TestCarriedLostAnswers(t *testing.T) {
	c, i, _ := carrying(t, 2)
	const writers, places = 4, 8
	const part = 2048
	var cls []*client.Client
	for w := range writers {
		cl := client.New(client.Config{Cluster: c.Cluster, Gateway: fmt.Sprint("w", w), Kind: "test", Patience: 10 * time.Second, Remember: 1 << 20, CacheBytes: 1 << 16})
		defer cl.Close()
		cls = append(cls, cl)
	}
	zero := make([]byte, writers*places*part)
	if _, err := cls[0].WriteAt(t.Context(), i.Ino, []client.Span{{Data: zero}}, 1); err != nil {
		t.Fatal(err)
	}
	c.hook(func(what string) error {
		if (what == "after:command:patch" || what == "after:command:fold") && rand.IntN(15) == 0 {
			return errors.New("lost")
		}
		return nil
	})
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	var made, seen [writers * places]atomic.Uint64
	var wg sync.WaitGroup
	for w, cl := range cls {
		wg.Go(func() {
			for n := uint64(1); ctx.Err() == nil; n++ {
				at := w*places + rand.IntN(places)
				d := bytes.Repeat([]byte{byte(n), byte(n >> 8)}, part/2)
				seen[at].Store(n) // it can be seen from now on
				if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Off: int64(at * part), Data: d}}, 0); err != nil {
					t.Error(err)
					return
				}
				made[at].Store(n)
			}
		})
		wg.Go(func() {
			p := make([]byte, part)
			for ctx.Err() == nil {
				at := rand.IntN(writers * places)
				least := made[at].Load()
				if _, _, err := cl.ReadAt(t.Context(), i.Ino, p, int64(at*part)); err != nil {
					t.Error(err)
					return
				}
				most := seen[at].Load()
				got := uint64(p[0]) | uint64(p[1])<<8
				if got < least || got > most || !bytes.Equal(p, bytes.Repeat(p[:2], part/2)) {
					t.Errorf("place %d is %d, and was between %d and %d", at, got, least, most)
					return
				}
			}
		})
	}
	for ctx.Err() == nil {
		time.Sleep(2 * time.Second)
		c.NewMaster()
	}
	wg.Wait()
	c.on.Store(nil)
	sound(t, c.Cluster)
}

func latest(t *testing.T, cl *client.Client, i *meta.Inode) *meta.Inode {
	t.Helper()
	now, err := cl.Inode(t.Context(), i.Ino)
	if err != nil {
		t.Fatal(err)
	}
	return now
}
