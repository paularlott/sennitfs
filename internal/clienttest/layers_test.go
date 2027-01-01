package clienttest

import (
	"bytes"
	"context"
	"errors"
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

const lcs = 256 << 10 // big enough for layers

func layered(t *testing.T, name string, size uint32) (*Cluster, *meta.Bucket) {
	c, cl, _ := setup(t)
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: name, Copies: 2, FileMode: 0644, DirMode: 0755, ChunkSize: size})
	if err != nil {
		t.Fatal(err)
	}
	return c, b
}

// sound looks for contradictions in the metadata.
func sound(t *testing.T, c *Cluster) {
	t.Helper()
	for _, p := range c.Check() {
		t.Error(p)
	}
}

func places(t *testing.T, c *Cluster, ino uint64) (l []meta.Place) {
	t.Helper()
	if err := c.State.View(func(v *meta.View) (err error) { _, l, err = v.Pieces(ino, 0, meta.MaxPieces); return err }); err != nil {
		t.Fatal(err)
	}
	return l
}

func most(t *testing.T, c *Cluster, i *meta.Inode) (layers, pieces int) {
	t.Helper()
	l := places(t, c, i.Ino)
	for _, p := range l {
		layers = max(layers, len(p.Piece.Layers))
	}
	return layers, len(l)
}

// Small and large writes, cuts and reads by two servers against a model.
func TestLayers(t *testing.T) {
	for _, remember := range []bool{false, true} {
		t.Run(fmt.Sprint("remembering ", remember), func(t *testing.T) {
			t.Parallel()
			c, b := layered(t, "layers", lcs)
			var cls []*client.Client
			for n := range 2 {
				cl := c.Client(fmt.Sprint("l", n))
				if remember {
					cl = c.remembering(fmt.Sprint("l", n), 1000)
				}
				defer cl.Close()
				cls = append(cls, cl)
			}
			i, err := cls[0].Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File, Mode: 0640})
			if err != nil {
				t.Fatal(err)
			}
			model := random(6 * lcs)
			if _, err := cls[0].WriteAt(t.Context(), i.Ino, []client.Span{{Data: slices.Clone(model)}}, 0); err != nil {
				t.Fatal(err)
			}
			seen := 0
			for n := range 1500 {
				x := cls[rand.IntN(8)/7] // the same one mostly, as then its memory is used
				switch k := rand.IntN(100); {
				case k < 2:
					size := rand.IntN(7 * lcs)
					if _, err := x.Truncate(t.Context(), i.Ino, int64(size), 0); err != nil {
						t.Fatal(err)
					}
					if size <= len(model) {
						model = slices.Clone(model[:size])
					} else {
						model = append(model, make([]byte, size-len(model))...)
					}
				case k < 30:
					p := make([]byte, rand.IntN(lcs/2)+1)
					off := rand.IntN(len(model) + 100)
					c.Heard() // what is written is right without
					got, now, err := x.ReadAt(t.Context(), i.Ino, p, int64(off))
					if err != nil && err != io.EOF {
						t.Fatal(err)
					}
					end := min(off+len(p), len(model))
					if off < len(model) && !bytes.Equal(p[:got], model[off:end]) || int(now.Size) != len(model) {
						t.Fatalf("step %d: read %d+%d differs", n, off, len(p))
					}
				default:
					var spans []client.Span
					for range rand.IntN(3) + 1 {
						size := rand.IntN(8 << 10)
						if rand.IntN(40) == 0 {
							size = rand.IntN(2 * lcs)
						}
						s := client.Span{Off: int64(rand.IntN(6 * lcs)), Data: random(size + 1)}
						spans = append(spans, s)
						if end := int(s.Off) + len(s.Data); end > len(model) {
							model = append(model, make([]byte, end-len(model))...)
						}
						copy(model[s.Off:], s.Data)
					}
					if _, err := x.WriteAt(t.Context(), i.Ino, spans, 0); err != nil {
						t.Fatal(err)
					}
				}
				if n%50 == 0 {
					l, _ := most(t, c, i)
					seen = max(seen, l)
				}
			}
			if seen < 5 {
				t.Errorf("at most %d layers seen: this tests little", seen)
			}
			c.Heard()
			for n, cl := range append(cls, c.Client("fresh")) {
				now, err := cl.Inode(t.Context(), i.Ino)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(content(t, cl, now), model) {
					t.Fatalf("content differs at the end for %d", n)
				}
			}
			sound(t, c)
		})
	}
}

// Many write one chunk at once while it is folded all the time, and some
// answers are lost. Nothing acknowledged may be lost, and the layers stay few.
func TestLayersManyWriters(t *testing.T) {
	c, b := layered(t, "many", lcs)
	cl0 := c.Client("x")
	defer cl0.Close()
	i, err := cl0.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl0.WriteAt(t.Context(), i.Ino, []client.Span{{Data: make([]byte, lcs)}}, 0); err != nil {
		t.Fatal(err)
	}
	var folds, n atomic.Int64
	c.Fail = func(what string) error {
		if what == "command:fold" {
			folds.Add(1)
		}
		if n.Add(1)%97 == 0 && (what == "command:patch" || what == "after:command:patch" || what == "after:command:fold") {
			return errors.New("lost")
		}
		return nil
	}
	const writers, times, part = 6, 200, 512
	last := make([][]byte, writers*16)
	var wg sync.WaitGroup
	for w := range writers {
		cl := c.remembering(fmt.Sprint("w", w), 1000)
		defer cl.Close()
		wg.Go(func() {
			for range times {
				at := w + writers*rand.IntN(16) // each has its own places, between the others'
				data := random(part)
				if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Off: int64(at * part), Data: data}}, 0); err != nil {
					t.Error(err)
					return
				}
				last[at] = data
			}
		})
	}
	wg.Wait()
	want := make([]byte, lcs)
	for at, d := range last {
		copy(want[at*part:], d)
	}
	now, _ := cl0.Inode(t.Context(), i.Ino)
	if !bytes.Equal(content(t, cl0, now), want) {
		t.Fatal("a write was lost")
	}
	t.Log("folds asked for:", folds.Load())
	sound(t, c)
}

// Appending in small steps, as a database's log is, is folded on the way, and
// what is left when it stops too.
func TestLayersFolded(t *testing.T) {
	c, b := layered(t, "fold", lcs)
	cl := c.remembering("x", 1000)
	defer cl.Close()
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File})
	if err != nil {
		t.Fatal(err)
	}
	var want []byte
	for range 150 {
		d := random(2000)
		if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Off: int64(len(want)), Data: d}}, 7); err != nil {
			t.Fatal(err)
		}
		want = append(want, d...)
	}
	if l, _ := most(t, c, i); l < 8 || l > 150 {
		t.Errorf("%d layers", l)
	}
	before, _ := cl.Inode(t.Context(), i.Ino)
	written := func() (at int64) {
		c.State.View(func(v *meta.View) error {
			for _, x := range v.Chunks(nil, meta.MaxPieces) {
				for _, u := range x.Uses {
					at = max(at, u.At)
				}
			}
			return nil
		})
		return at
	}
	last := written()
	for stop := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if l, _ := most(t, c, i); l < 8 {
			break
		}
		if time.Now().After(stop) {
			t.Fatal("still not folded")
		}
	}
	now, _ := c.Client("y").Inode(t.Context(), i.Ino)
	if now.Data != before.Data || now.Mtime != before.Mtime || now.Version != before.Version {
		t.Error("folding changed the file")
	}
	if at := written(); at != last || last == 0 {
		t.Errorf("folding counts as writing: %d, not %d", at, last)
	}
	if !bytes.Equal(content(t, cl, now), want) {
		t.Error("content differs")
	}
	sound(t, c)
}

// A fold that comes late, after the piece was replaced or cut, does nothing.
func TestFoldLate(t *testing.T) {
	c, b := layered(t, "late", lcs)
	cl := c.Client("x")
	defer cl.Close()
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File})
	if err != nil {
		t.Fatal(err)
	}
	base := random(lcs)
	write := func(off int, d []byte) {
		t.Helper()
		if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Off: int64(off), Data: d}}, 0); err != nil {
			t.Fatal(err)
		}
	}
	for name, between := range map[string]func(){
		"replaced":           func() { write(0, base) },
		"replaced, changed":  func() { write(0, base); write(100, []byte("again")) },
		"cut":                func() { cl.Truncate(t.Context(), i.Ino, 1000, 0) },
		"cut, longer, layer": func() { cl.Truncate(t.Context(), i.Ino, 1000, 0); write(0, base); write(9000, []byte("x")) },
	} {
		write(0, base)
		write(50, []byte("changed"))
		p := places(t, c, i.Ino)[0].Piece
		if len(p.Layers) != 1 {
			t.Fatalf("%s: %d layers", name, len(p.Layers))
		}
		between()
		now, _ := cl.Inode(t.Context(), i.Ino)
		want := content(t, cl, now)
		// Any stored chunk will do, as this has to be refused.
		err := cl.Do(context.WithoutCancel(t.Context()), "fold", &meta.Fold{Ino: i.Ino, Idx: 0, Stamp: p.Stamp, Upto: p.Layers[0].Seq, New: p.Hash, Size: p.Size}, nil)
		if meta.CodeOf(err) != meta.Changed {
			t.Errorf("%s: %v", name, err)
		}
		if !bytes.Equal(content(t, cl, now), want) {
			t.Errorf("%s: a late fold changed the content", name)
		}
	}
	sound(t, c)
}

// Buckets with chunks of different sizes, and copies between them.
func TestChunkSizes(t *testing.T) {
	c, cl, b := setup(t)
	for _, bad := range []uint32{1, 5000, 2048, 8 << 20} {
		if _, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "bad", Copies: 2, ChunkSize: bad}); meta.CodeOf(err) != meta.Invalid {
			t.Errorf("%d: %v", bad, err)
		}
	}
	big, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "large", Copies: 2, ChunkSize: lcs})
	if err != nil {
		t.Fatal(err)
	}
	data := random(3*lcs + 77)
	one, two := put(t, cl, b, "a/f", data), put(t, cl, big, "a/f", data)
	if _, n := most(t, c, two); n != 4 {
		t.Errorf("%d pieces of %d", n, lcs)
	}
	if _, n := most(t, c, one); n != (len(data)+cs-1)/cs {
		t.Errorf("%d pieces of %d", n, cs)
	}
	for _, i := range []*meta.Inode{one, two} {
		if !bytes.Equal(content(t, cl, i), data) {
			t.Error("content differs")
		}
	}
	// Parts put together in the other bucket have to be cut anew.
	for _, x := range []struct {
		from *meta.Inode
		to   *meta.Bucket
	}{{one, big}, {two, b}, {two, big}} {
		built, err := cl.Join(t.Context(), x.to, []uint64{x.from.Ino})
		if err != nil {
			t.Fatal(err)
		}
		i, err := cl.Put(t.Context(), &meta.PutObject{Bucket: x.to.Name, Path: "joined"}, built)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(content(t, cl, i), data) {
			t.Error("content differs after joining")
		}
	}
	sound(t, c)
}

// What is written while a piece is being folded stays, and a cut that doesn't
// know of a layer beyond the new end is refused.
func TestFoldMeanwhile(t *testing.T) {
	c, b := layered(t, "meanwhile", lcs)
	cl, other := c.Client("x"), c.Client("y")
	defer cl.Close()
	defer other.Close()
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File})
	if err != nil {
		t.Fatal(err)
	}
	want := random(lcs - 5000)
	write := func(cl *client.Client, off int, d []byte) {
		t.Helper()
		if n := off + len(d); n > len(want) {
			want = append(want, make([]byte, n-len(want))...)
		}
		copy(want[off:], d) // before, as the write can begin folding
		if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Off: int64(off), Data: d}}, 0); err != nil {
			t.Error(err)
		}
	}
	write(cl, 0, slices.Clone(want))
	write(cl, 300, random(1000)) // is covered while it is folded
	var once sync.Once
	folded := make(chan bool)
	c.Fail = func(what string) error {
		if what == "command:fold" {
			once.Do(func() {
				write(other, 0, random(2000))
				write(other, 70_000, random(100))
				write(other, len(want)+1000, random(100))
				close(folded)
			})
		}
		return nil
	}
	for k := range 63 { // with the one before, enough
		write(cl, 10_000+k*700, random(600))
	}
	select {
	case <-folded:
	case <-time.After(10 * time.Second):
		t.Fatal("not folded")
	}
	for stop := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if l, _ := most(t, c, i); l <= 3 {
			break
		} else if time.Now().After(stop) {
			t.Fatalf("%d layers", l)
		}
	}
	now, _ := other.Inode(t.Context(), i.Ino)
	if !bytes.Equal(content(t, other, now), want) {
		t.Fatal("content differs after folding")
	}
	write(cl, len(want)+500, []byte("end"))
	if err := cl.Do(t.Context(), "truncate", &meta.Truncate{Ino: i.Ino, Size: uint64(len(want) - 2)}, nil); meta.CodeOf(err) != meta.Changed {
		t.Errorf("cut within a layer: %v", err)
	}
	sound(t, c)
}
