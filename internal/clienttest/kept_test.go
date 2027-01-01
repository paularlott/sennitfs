package clienttest

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// What a kernel may keep for long it is told to forget: when another changes it,
// when a folder is taken, when there is no room for it here, and all of it once
// contact is lost, without anybody asking for anything.
func TestKept(t *testing.T) {
	c, err := New(t.TempDir(), 1, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var cut atomic.Bool
	c.Fail = func(what string) error {
		if what == "watch" && cut.Load() {
			return errors.New("cut off")
		}
		return nil
	}
	ctx := t.Context()
	w := c.Client("w")
	defer w.Close()
	b, err := w.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 1})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	told := map[client.Known]bool{}
	note := func(k client.Known) { mu.Lock(); defer mu.Unlock(); told[k] = true }
	a := client.New(client.Config{Cluster: c, Gateway: "a", Kind: "test", Patience: 10 * time.Second, Remember: 200 * 500,
		OnTouched: func(kind meta.KeyKind, ino uint64, name string) {
			if kind != meta.KeyEntry {
				name = ""
			}
			note(client.Known{Ino: ino, Name: name})
		},
		OnStale: func(l []client.Known) {
			for _, k := range l {
				note(k)
			}
		}})
	defer a.Close()
	dir := func(name string, files int) (d uint64, inos []uint64) {
		i, err := w.Make(ctx, &meta.Make{Parent: b.Root, Name: name, Kind: meta.Dir, Mode: 0755})
		if err != nil {
			t.Fatal(err)
		}
		for n := range files {
			f, err := w.Make(ctx, &meta.Make{Parent: i.Ino, Name: fmt.Sprint("f", n), Kind: meta.File, Mode: 0644})
			if err != nil {
				t.Fatal(err)
			}
			inos = append(inos, f.Ino)
		}
		return i.Ino, inos
	}
	keeps := func(d uint64, inos []uint64) {
		t.Helper()
		eventually(t, "it is known", func() bool {
			if _, err := a.ReadDir(ctx, d, "", 1000); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Inode(ctx, d); err != nil {
				t.Fatal(err)
			}
			for n, i := range inos {
				if at, name, attrs := a.Keeps(i); !name || !attrs || at != (client.Known{Ino: d, Name: fmt.Sprint("f", n)}) {
					return false
				}
			}
			return true
		})
		if _, name, _ := a.Keeps(d); name {
			t.Error("a folder's name is kept")
		}
		mu.Lock()
		defer mu.Unlock()
		clear(told)
	}
	forgets := func(why string, d uint64, inos []uint64, both bool) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		for n, i := range inos {
			if k := (client.Known{Ino: d, Name: fmt.Sprint("f", n)}); both && !told[k] || !told[client.Known{Ino: i}] {
				t.Fatalf("%s: %v of %d isn't told", why, k, i)
			}
		}
	}
	d, inos := dir("d", 10)
	keeps(d, inos)

	m := uint32(0600)
	if _, err := w.SetAttr(ctx, &meta.SetAttr{Ino: inos[3], Attrs: meta.Attrs{Mode: &m}}); err != nil {
		t.Fatal(err)
	}
	c.Heard()
	mu.Lock()
	if !told[client.Known{Ino: inos[3]}] || told[client.Known{Ino: inos[4]}] {
		t.Error("one changed, and that isn't what was told")
	}
	mu.Unlock()

	keeps(d, inos)
	if err := w.Do(ctx, "hold", &meta.Hold{Dir: d}, nil); err != nil {
		t.Fatal(err)
	}
	c.Heard()
	forgets("another took the folder", d, inos, true)

	keeps(d, inos)
	for n := range 4 {
		o, l := dir(fmt.Sprint("o", n), 100)
		if _, err := a.ReadDir(ctx, o, "", 1000); err != nil {
			t.Fatal(err)
		}
		_ = l
	}
	forgets("there is no room", d, inos, true)

	keeps(d, inos)
	cut.Store(true)
	time.Sleep(watch.Lease + 250*time.Millisecond)
	forgets("contact was lost", d, inos, true)
	for _, i := range inos {
		if _, name, attrs := a.Keeps(i); name || attrs {
			t.Fatal("it is kept without contact")
		}
	}
	cut.Store(false)
	keeps(d, inos)
}
