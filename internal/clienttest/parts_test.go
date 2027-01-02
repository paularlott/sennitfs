package clienttest

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

type partsRig struct {
	t    *testing.T
	c    *Cluster
	w, r *client.Client
	ino  uint64
	data []byte // of the file
	fail atomic.Pointer[func(what string) error]
}

func newParts(t *testing.T, chunk, size int, cfg client.Config) *partsRig {
	t.Helper()
	c, err := New(t.TempDir(), 3, uint32(chunk))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	x := &partsRig{t: t, c: c, data: random(size)}
	c.Fail = func(what string) error {
		if f := x.fail.Load(); f != nil {
			return (*f)(what)
		}
		return nil
	}
	cfg.Cluster, cfg.Gateway, cfg.Kind, cfg.Patience, cfg.Remember = c, "reader", "test", 10*time.Second, 1<<20
	x.w, x.r = c.Client("writer"), client.New(cfg)
	t.Cleanup(func() { x.w.Close(); x.r.Close() })
	b, err := x.w.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	i := put(t, x.w, b, "f", x.data)
	x.ino = i.Ino
	eventually(t, "that it remembers", func() bool { x.r.Inode(t.Context(), i.Ino); return x.r.Remembered(i.Ino) != nil })
	return x
}

func (x *partsRig) failing(f func(what string) error) { x.fail.Store(&f) }

func (x *partsRig) read(off, n int) {
	x.t.Helper()
	p := make([]byte, n)
	k, _, err := x.r.ReadAt(x.t.Context(), x.ino, p, int64(off))
	if err != nil && err != io.EOF || k != max(min(n, len(x.data)-off), 0) || !bytes.Equal(p[:k], x.data[off:off+k]) {
		x.t.Fatalf("%d bytes from %d: %d bytes that are right: %v, %v", n, off, k, bytes.Equal(p[:k], x.data[off:off+k]), err)
	}
}

func (x *partsRig) parts() int {
	x.c.mu.Lock()
	defer x.c.mu.Unlock()
	return x.c.Parts
}

// What is read here and there is right, also just after another client changed
// it in small and in large parts, and whole chunks aren't fetched for it.
func TestParts(t *testing.T) {
	for _, chunk := range []int{64 << 10, 1 << 20} {
		t.Run(fmt.Sprint(chunk), func(t *testing.T) {
			x := newParts(t, chunk, 60<<20+777, client.Config{CacheBytes: 16 << 20})
			var gets atomic.Int32
			x.failing(func(what string) error {
				if strings.HasPrefix(what, "get:") {
					gets.Add(1)
				}
				return nil
			})
			for range 1000 {
				x.read(rand.IntN(len(x.data)), 1+rand.IntN(16<<10))
			}
			n := x.parts()
			if whole := int(gets.Load()) - n; n < 800 || whole > 100 {
				t.Errorf("1000 reads fetched %d parts and %d whole chunks", n, whole)
			}
			// The same again comes from memory.
			at := rand.IntN(len(x.data) - 9000)
			x.read(at, 9000)
			was := gets.Load()
			x.read(at, 9000)
			x.read(at+3000, 5000)
			if gets.Load() != was {
				t.Error("what was just read was fetched again")
			}
			for n := range 400 {
				size := 1 + rand.IntN(8<<10)
				if n%20 == 0 {
					size = 1 + rand.IntN(3<<20)
				}
				off := rand.IntN(len(x.data) - size)
				b := random(size)
				if _, err := x.w.WriteAt(t.Context(), x.ino, []client.Span{{Off: int64(off), Data: b}}, 1); err != nil {
					t.Fatal(err)
				}
				copy(x.data[off:], b)
				x.c.Heard()
				from := max(off-rand.IntN(10_000), 0)
				x.read(from, 1+rand.IntN(20_000))
				x.read(off+size/2, 4096)
			}
			for off := 0; off < len(x.data); off += 1 << 20 {
				x.read(off, 1<<20)
			}
		})
	}
}

// A part that isn't as it was stored is never returned: another copy is read, and
// the bad one reported. If all are bad the read fails.
func TestPartSpoiled(t *testing.T) {
	x := newParts(t, 1<<20, 20<<20, client.Config{})
	var all atomic.Bool
	x.c.mu.Lock()
	x.c.Spoil = func(from string, p *chunkstore.Part) {
		if from == "s1" || all.Load() {
			p.Data[rand.IntN(len(p.Data))] ^= 1 << rand.IntN(8)
		}
	}
	x.c.mu.Unlock()
	for range 300 {
		x.read(rand.IntN(len(x.data)), 4096)
	}
	x.c.mu.Lock()
	bad := len(x.c.Bad)
	for _, cp := range x.c.Bad {
		if cp.Server != "s1" {
			t.Errorf("a copy on %s was reported", cp.Server)
		}
	}
	x.c.mu.Unlock()
	if bad == 0 {
		t.Error("no copy was reported, so this tests nothing")
	}
	all.Store(true)
	x2 := client.New(client.Config{Cluster: x.c, Gateway: "other", Kind: "test", Patience: time.Second, Remember: 1 << 20})
	defer x2.Close()
	eventually(t, "that it remembers", func() bool { x2.Inode(t.Context(), x.ino); return x2.Remembered(x.ino) != nil })
	if n, _, err := x2.ReadAt(t.Context(), x.ino, make([]byte, 4096), 10<<20); err == nil {
		t.Errorf("%d bytes were read of copies that are all bad", n)
	}
}

// Several programs that read one file in order, each elsewhere, get whole chunks
// ahead, as a single one does.
func TestReadersInOrder(t *testing.T) {
	x := newParts(t, 1<<20, 64<<20, client.Config{})
	var wg sync.WaitGroup
	for n := range 4 {
		wg.Go(func() {
			for off := n * 16 << 20; off < (n+1)*16<<20; off += 32 << 10 {
				p := make([]byte, 32<<10)
				if _, _, err := x.r.ReadAt(t.Context(), x.ino, p, int64(off)); err != nil && err != io.EOF || !bytes.Equal(p, x.data[off:off+len(p)]) {
					t.Errorf("at %d: %v", off, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if n := x.parts(); n > 4*16 {
		t.Errorf("%d parts were fetched", n)
	}
}

// A chunk that is read here and there again and again gets into the disk cache.
func TestPartsToDisk(t *testing.T) {
	x := newParts(t, 1<<20, 20<<20, client.Config{DiskCache: t.TempDir() + "=1GB", CacheBytes: 1 << 20})
	for range 2000 {
		x.read(rand.IntN(len(x.data)), 4096)
		time.Sleep(time.Millisecond) // the chunks get there meanwhile, also on a busy machine
	}
	was := x.parts()
	if was > 1000 {
		t.Errorf("%d parts were fetched", was)
	}
	x.failing(func(what string) error {
		if strings.HasPrefix(what, "get:") {
			return fmt.Errorf("down")
		}
		return nil
	})
	for range 100 {
		x.read(rand.IntN(len(x.data)), 4096)
	}
}

// Programs that go through a tree get small files ahead, where they are being
// asked for many at once, by one reader or by several.
func TestAhead(t *testing.T) {
	const folders, files = 40, 30
	for _, readers := range []int{1, 4} {
		x := newParts(t, 1<<20, 1, client.Config{})
		b, err := x.w.Bucket(t.Context(), "demo")
		if err != nil {
			t.Fatal(err)
		}
		var dirs []uint64
		for d := range folders {
			i, err := x.w.Make(t.Context(), &meta.Make{Parent: b.Root, Name: fmt.Sprintf("d%02d", d), Kind: meta.Dir, Mode: 0755})
			if err != nil {
				t.Fatal(err)
			}
			dirs = append(dirs, i.Ino)
			for f := range files {
				put(t, x.w, b, fmt.Sprintf("d%02d/f%02d", d, f), []byte(fmt.Sprintf("%d in %d", f, d)))
			}
		}
		var pieces atomic.Int32
		x.failing(func(what string) error {
			if what == "query:pieces" {
				pieces.Add(1)
			}
			return nil
		})
		lists := make([][]*meta.Inode, folders)
		for d, ino := range dirs {
			p, err := x.r.ReadDir(t.Context(), ino, "", 1000)
			if err != nil || len(p.List) != files {
				t.Fatal(len(p.List), err)
			}
			lists[d] = p.List
		}
		var wg sync.WaitGroup
		for k := range readers {
			wg.Go(func() {
				for d := k; d < folders; d += readers {
					x.r.ReadDir(t.Context(), dirs[d], "", 1000) // again, as many do
					for f, i := range lists[d] {
						p := make([]byte, 100)
						if n, _, err := x.r.ReadAt(t.Context(), i.Ino, p, 0); err != nil && err != io.EOF || string(p[:n]) != fmt.Sprintf("%d in %d", f, d) {
							t.Errorf("%q, %v", p[:n], err)
						}
						time.Sleep(100 * time.Microsecond)
					}
				}
			})
		}
		wg.Wait()
		// Without batches it is about one for each file.
		if n := pieces.Load(); n > folders*files/3 {
			t.Errorf("%d readers: %d queries for %d files", readers, n, folders*files)
		} else {
			t.Log(readers, "readers:", n, "queries for", folders*files, "files")
		}
	}
}

// With one block those around it come too, but not when memory is needed for others.
func TestPartsAround(t *testing.T) {
	x := newParts(t, 1<<20, 20<<20, client.Config{CacheBytes: 4 << 20})
	x.read(5<<20+20<<10, 4096) // the second of four
	was := x.parts()
	for n := range 4 {
		x.read(5<<20+16<<10+n*4096, 4096)
	}
	x.read(5<<20+16<<10+100, 15000)
	if n := x.parts(); n != was {
		t.Errorf("%d more were fetched for what is beside it", n-was)
	}
	x.read(5<<20+28<<10, 8192) // half of it is there
	x.read(5<<20+24<<10, 16<<10)
	if n := x.parts(); n != was+1 {
		t.Errorf("%d more were fetched for one", n-was)
	}
	for range 3000 {
		x.read(rand.IntN(len(x.data)/4096)*4096, 4096)
	}
	was = x.parts()
	for range 200 { // three of ten are in memory
		at := rand.IntN(len(x.data)/16384) * 16384
		x.read(at, 4096)
		x.read((at+7<<20)%len(x.data)/4096*4096, 4096) // so that it isn't read in order
		x.read(at+8192, 4096)
	}
	if n := x.parts() - was; n < 350 {
		t.Errorf("%d were fetched for 600 blocks with memory full", n)
	}
}
