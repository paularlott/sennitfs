package client

import (
	"bytes"
	"crypto/rand"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

func openCache(t *testing.T, at string, size int64) *diskCache {
	t.Helper()
	d, err := newDiskCache(at, size, false, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	return d
}

func randomChunk(n int) (meta.Hash, []byte) {
	b := make([]byte, n)
	rand.Read(b)
	return chunkstore.Sum(b), b
}

func used(t *testing.T, at string) (n int64) {
	filepath.WalkDir(at, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if i, err := e.Info(); err == nil {
				n += room(i.Size())
			}
		}
		return nil
	})
	return n
}

func TestDiskCache(t *testing.T) {
	at := filepath.Join(t.TempDir(), "cache")
	a, b := openCache(t, at, 1<<30), openCache(t, at, 1<<30)
	h, x := randomChunk(100_000)
	same := bytes.Repeat([]byte("compresses "), 10_000)
	hs := chunkstore.Sum(same)
	for _, x := range [][]byte{x, same} {
		if err := a.save(chunkstore.Sum(x), x); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(b.get(h), x) || !bytes.Equal(b.get(hs), same) {
		t.Error("another doesn't find it")
	}
	if n := used(t, at); n > 150_000 {
		t.Error("not compressed", n)
	}
	if i, err := os.Stat(a.folder(0)); err != nil || i.Mode().Perm() != 0700 {
		t.Error("others can read it", i.Mode(), err)
	}

	// Damaged, cut short and empty ones aren't used, and go.
	_, path := a.file(h)
	good, _ := os.ReadFile(path)
	bad := bytes.Clone(good)
	bad[500]++
	for _, raw := range [][]byte{bad, good[:4096], {}, {1, 2, 3}} {
		os.WriteFile(path, raw, 0600)
		if a.get(h) != nil {
			t.Error("a damaged chunk was used", len(raw))
		}
		if _, err := os.Stat(path); err == nil {
			t.Error("it is still there")
		}
	}

	// Emptied by hand while in use.
	os.RemoveAll(at)
	if a.get(h) != nil {
		t.Error("it isn't there")
	}
	if err := a.save(h, x); err != nil || !bytes.Equal(b.get(h), x) {
		t.Error("can't go on after the folder was emptied", err)
	}
}

func TestDiskCacheSize(t *testing.T) {
	at := t.TempDir()
	const size = 64 << 20
	l := []*diskCache{openCache(t, at, size), openCache(t, at, size), openCache(t, at, size)}
	h, x := randomChunk(20_000)
	if err := l[0].save(h, x); err != nil {
		t.Fatal(err)
	}
	stay := filepath.Join(l[0].folder(int(h[0])%cacheFolders), "notes.txt")
	os.WriteFile(stay, x, 0600)
	var wg sync.WaitGroup
	var old sync.RWMutex // nobody makes room between the file being made old and its use
	for _, d := range l {
		wg.Go(func() {
			for i := range 2500 {
				h2, x := randomChunk(20_000)
				old.RLock()
				err := d.save(h2, x)
				old.RUnlock()
				if err != nil {
					t.Error(err)
				}
				if i%50 == 0 {
					_, path := d.file(h) // as if the last use was long ago
					old.Lock()
					if ago := time.Now().Add(-time.Hour); d == l[0] {
						os.Chtimes(path, ago, ago)
					}
					x := d.get(h)
					old.Unlock()
					if x == nil {
						t.Error("what is in use went")
						return
					}
				}
			}
		})
	}
	wg.Wait()
	if n := used(t, at); n > size || n < size/2 {
		t.Error("in all", n>>20, "MiB")
	}
	if _, err := os.Stat(stay); err != nil {
		t.Error("a file that isn't its own went")
	}
	for i := range cacheFolders {
		l[0].max /= 2
		l[0].tidy(i)
		l[0].max *= 2
	}
	if n := used(t, at); n > size/2+1<<20 {
		t.Error("with a smaller size", n>>20, "MiB")
	}
}

func TestParseCache(t *testing.T) {
	if f, n, err := ParseCache("/a=b/c=10GB"); f != "/a=b/c" || n != 10e9 || err != nil {
		t.Error(f, n, err)
	}
	for _, s := range []string{"/a", "=10GB", "/a=", "/a=many", "/a=5MB"} {
		if _, _, err := ParseCache(s); err == nil {
			t.Error(s)
		}
	}
}
