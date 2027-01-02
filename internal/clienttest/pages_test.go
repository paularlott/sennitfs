package clienttest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// The next page of a large folder is fetched while a program still uses the one
// before. What changes meanwhile is listed as it is then, and a listing that begins
// after a change has it.
func TestPagesAhead(t *testing.T) {
	c, err := New(t.TempDir(), 1, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := t.Context()
	open := func(name string) *client.Client {
		return client.New(client.Config{Cluster: c, Gateway: name, Kind: "test", Patience: 10 * time.Second, Remember: 1 << 20})
	}
	a, b := open("a"), open("b")
	defer a.Close()
	defer b.Close()
	bu, err := a.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 1})
	if err != nil {
		t.Fatal(err)
	}
	make := func(c *client.Client, name string) uint64 {
		t.Helper()
		i, err := c.Make(ctx, &meta.Make{Parent: bu.Root, Name: name, Kind: meta.File, Mode: 0644})
		if err != nil {
			t.Fatal(err)
		}
		return i.Ino
	}
	inos := map[string]uint64{}
	for n := range 100 {
		name := fmt.Sprintf("f%03d", n)
		inos[name] = make(a, name)
	}
	page := func(ctx context.Context, after string) *meta.DirPage {
		t.Helper()
		p, err := a.ReadDir(ctx, bu.Root, after, 10)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	rest := func(after string) map[string]*meta.Inode {
		t.Helper()
		l := map[string]*meta.Inode{}
		for {
			p := page(ctx, after)
			for _, i := range p.List {
				if l[i.Name] != nil {
					t.Fatal("twice: ", i.Name)
				}
				l[i.Name], after = i, i.EntryKey()
			}
			if !p.More {
				return l
			}
		}
	}
	for round := range 30 {
		first := page(ctx, "")
		if len(first.List) != 10 || !first.More {
			t.Fatal(len(first.List), first.More)
		}
		if round%3 > 0 {
			time.Sleep(time.Duration(round%3) * 5 * time.Millisecond) // the next one is here, or not yet
		}
		// This client's own changes show at once.
		mode, changed, gone := uint32(0600+round%8), fmt.Sprintf("f%03d", 12+round%5), fmt.Sprintf("f%03d", 30+round)
		if _, err := a.SetAttr(ctx, &meta.SetAttr{Ino: inos[changed], Attrs: meta.Attrs{Mode: &mode}}); err != nil {
			t.Fatal(err)
		}
		if err := a.Remove(ctx, bu.Root, gone, false); err != nil {
			t.Fatal(err)
		}
		soon := fmt.Sprintf("f%03d", 18)
		if err := a.Remove(ctx, bu.Root, soon, false); err != nil {
			t.Fatal(err)
		}
		l := rest(first.List[9].EntryKey())
		if l[changed] == nil || l[changed].Mode != mode {
			t.Fatalf("%s has mode %o and not %o", changed, l[changed].Mode, mode)
		}
		if l[gone] != nil || l[soon] != nil {
			t.Fatal("a file that was removed is listed")
		}
		if want := 90 - 1 - round - 1; len(l) != want {
			t.Fatalf("%d files and not %d", len(l), want)
		}
		// Those of another show in a listing that begins later, although one has begun.
		page(ctx, "")
		time.Sleep(3 * time.Millisecond)
		inos[soon] = make(b, soon)
		if l := rest(""); l[soon] == nil {
			t.Fatal("a file that was there before the listing began isn't in it")
		}
	}
}
