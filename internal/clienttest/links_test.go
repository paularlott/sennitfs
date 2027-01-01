package clienttest

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A file with several names has one content, which is kept and counted once, and
// for as long as it has a name.
func TestLinkedContent(t *testing.T) {
	c, cl, b := setup(t)
	now := time.Now()
	c.Now = func() time.Time { return now }
	ctx := t.Context()
	data := random(3 * cs)
	i := put(t, cl, b, "d/one", data)
	d := i.Parent
	for _, name := range []string{"two", "three"} {
		if _, err := cl.Link(ctx, i.Ino, d, name); err != nil {
			t.Fatal(err)
		}
	}
	uses := func() (l []uint64) {
		c.State.View(func(v *meta.View) error {
			for _, p := range v.Check() {
				t.Error(p)
			}
			for _, x := range v.Chunks(nil, 100) {
				var n uint64
				for _, u := range x.Uses {
					n += uint64(u.N)
				}
				l = append(l, n)
			}
			return nil
		})
		return l
	}
	if got := fmt.Sprint(uses()); got != "[1 1 1]" {
		t.Errorf("chunks are used %s times", got)
	}
	// S3 lists each name with all of it, and the bucket has it once.
	l, err := cl.List(ctx, &meta.QList{Bucket: b.Name, Max: 100})
	if err != nil || len(l.Objects) != 4 { // the folder is one too, now that it wasn't only S3 that used it
		t.Fatal(l, err)
	}
	for n, name := range []string{"d/one", "d/three", "d/two"} {
		if e := l.Objects[n+1]; e.Path != name || e.Size != 3*cs {
			t.Errorf("listed %s with %+v", e.Path, e)
		}
	}
	if k, err := cl.Bucket(ctx, b.Name); err != nil || k.Files != 2 || k.Bytes != 3*cs {
		t.Errorf("counted %+v, %v", k, err)
	}
	// Written under one name, read under another.
	if _, err := cl.WriteAt(ctx, i.Ino, []client.Span{{Data: []byte("new")}}, 1); err != nil {
		t.Fatal(err)
	}
	copy(data, "new")
	is := func(path string, want []byte, nlink uint32) {
		t.Helper()
		i, err := cl.Path(ctx, b.Name, path)
		if err != nil {
			t.Fatal(path, err)
		}
		if !bytes.Equal(content(t, cl, i), want) || i.Nlink() != nlink || !strings.HasSuffix(path, "/"+i.Name) {
			t.Errorf("%s has something else: %+v", path, i)
		}
	}
	is("d/two", data, 3)
	// S3 puts another object at one name: the others keep what they had.
	put(t, cl, b, "d/one", []byte("object"))
	is("d/one", []byte("object"), 1)
	is("d/two", data, 2)
	is("d/three", data, 2)
	remove := func(name string) {
		t.Helper()
		want(t, cl.RemoveObject(ctx, &meta.RemoveObject{Bucket: b.Name, Path: name}), meta.OK)
	}
	purge := func() { c.Apply(meta.NewCommand("purge", &meta.Purge{Ino: i.Ino})) }
	remove("d/two")
	now = now.Add(48 * time.Hour)
	purge()
	is("d/three", data, 1)
	remove("d/three")
	if x, err := cl.Inode(ctx, i.Ino); err != nil || x.Nlink() != 0 || !bytes.Equal(content(t, cl, x), data) {
		t.Errorf("who has it open finds %+v, %v", x, err)
	}
	now = now.Add(48 * time.Hour)
	purge()
	_, err = cl.Inode(ctx, i.Ino)
	want(t, err, meta.Stale)
	if k, err := cl.Bucket(ctx, b.Name); err != nil || k.Files != 2 || k.Bytes != 6 {
		t.Errorf("counted %+v, %v", k, err)
	}
	uses()
}

// What can't be an object isn't one.
func TestSpecialNotListed(t *testing.T) {
	_, cl, b := setup(t)
	for k := meta.Symlink; k <= meta.BlockDev; k++ {
		r := &meta.Make{Parent: b.Root, Name: fmt.Sprint("k", k), Kind: k}
		if k == meta.Symlink {
			r.Target = "x"
		}
		if _, err := cl.Make(t.Context(), r); err != nil {
			t.Fatal(k, err)
		}
		_, err := cl.Path(t.Context(), b.Name, r.Name)
		want(t, err, meta.NoEntry)
	}
	put(t, cl, b, "f", nil)
	l, err := cl.List(t.Context(), &meta.QList{Bucket: b.Name, Max: 100})
	if err != nil || len(l.Objects) != 1 || l.Objects[0].Path != "f" {
		t.Error("listed: ", l, err)
	}
}

// Everybody who remembers a file, by whichever name, sees what changes of it.
func TestLinksRemembered(t *testing.T) {
	r := newRules(t)
	ctx := t.Context()
	d, e := r.mkdir(r.s3, "d"), r.mkdir(r.s3, "e")
	i, err := r.s3.Make(ctx, &meta.Make{Parent: d, Name: "f", Kind: meta.File, Mode: 0644})
	r.must(err)
	_, err = r.s3.Link(ctx, i.Ino, e, "g")
	r.must(err)
	clients := []*client.Client{r.a.Client, r.rem, r.s3}
	type name struct {
		dir  uint64
		name string
	}
	is := func(what string, size uint64, names ...name) {
		r.c.Heard()
		t.Helper()
		for n, c := range clients {
			for _, x := range []name{{d, "f"}, {e, "g"}, {e, "h"}} {
				var there bool
				for _, y := range names {
					there = there || x == y
				}
				got, err := c.Lookup(ctx, x.dir, x.name)
				if !there {
					if meta.CodeOf(err) != meta.NoEntry {
						t.Errorf("%s: client %d finds %s: %+v, %v", what, n, x.name, got, err)
					}
					continue
				}
				if err != nil || got.Ino != i.Ino || got.Size != size || got.Parent != x.dir || got.Name != x.name || int(got.Nlink()) != len(names) {
					t.Errorf("%s: client %d has %s as %+v, %v", what, n, x.name, got, err)
				}
			}
			for _, dir := range []uint64{d, e} {
				p, err := c.ReadDir(ctx, dir, "", 100)
				r.must(err)
				want := 0
				for _, y := range names {
					if y.dir == dir {
						want++
					}
				}
				if len(p.List) != want {
					t.Errorf("%s: client %d lists %d in a folder, not %d", what, n, len(p.List), want)
				}
				for _, x := range p.List {
					if x.Parent != dir || int(x.Nlink()) != len(names) || x.Size != size {
						t.Errorf("%s: client %d lists %+v", what, n, x)
					}
				}
			}
			if got, err := c.Inode(ctx, i.Ino); err != nil || got.Size != size || int(got.Nlink()) != len(names) {
				t.Errorf("%s: client %d has it as %+v, %v", what, n, got, err)
			}
		}
	}
	for n := range 20 { // the first few times until they have leases
		by := clients[n%3]
		f, g, h := name{d, "f"}, name{e, "g"}, name{e, "h"}
		size := uint64(n * 5)
		is("linked", size, f, g)
		_, err = by.WriteAt(ctx, i.Ino, []client.Span{{Off: int64(size), Data: []byte("12345")}}, int64(n+1))
		r.must(err)
		is("written", size+5, f, g)
		_, err = by.Link(ctx, i.Ino, e, "h")
		r.must(err)
		is("a third", size+5, f, g, h)
		r.must(by.Remove(ctx, d, "f", false))
		is("the first removed", size+5, g, h)
		_, err = by.Rename(ctx, &meta.Rename{FromParent: e, FromName: "h", ToParent: d, ToName: "f"})
		r.must(err)
		is("moved", size+5, f, g)
		time.Sleep(10 * time.Millisecond)
	}
}

// Files that are here only, in a held folder, can be given names.
func TestHoldLinks(t *testing.T) {
	r := newRules(t)
	ctx := t.Context()
	d, e := r.mkdir(r.a.Client, "d"), r.mkdir(r.a.Client, "e")
	f := r.fill(d, "f")
	other := r.fill(e, "o") // so that both are held
	i, err := r.a.Lookup(ctx, d, f)
	r.must(err)
	x, err := r.a.Link(ctx, i.Ino, e, "g")
	r.must(err)
	if x.Ino != i.Ino || x.Name != "g" || x.Nlink() != 2 {
		t.Errorf("linked as %+v", x)
	}
	r.seen(r.s3, d, f)
	r.seen(r.s3, e, other)
	if got, err := contentOf(ctx, r.s3, e, "g"); got != "draft "+f || err != nil {
		t.Errorf("g has %q, %v", got, err)
	}
	// A name that a draft has is taken.
	name := r.fill(e, "p")
	if _, err := r.a.Link(ctx, i.Ino, e, name); meta.CodeOf(err) != meta.Exists {
		t.Errorf("linked over a draft: %v", err)
	}
}

// A file that has other names isn't replaced in a gateway's memory: who asks for
// it by number, or by a name in another folder, would find it with a name more
// than it has.
func TestHoldNoReplacingLinked(t *testing.T) {
	r := newRules(t)
	ctx := t.Context()
	d, e := r.mkdir(r.s3, "d"), r.mkdir(r.s3, "e")
	i, err := r.s3.Make(ctx, &meta.Make{Parent: e, Name: "other", Kind: meta.File, Mode: 0644})
	r.must(err)
	_, err = r.s3.Link(ctx, i.Ino, d, "f")
	r.must(err)
	r.again(d)
	r.names(r.a.Client, d)
	r.a.Lookup(ctx, d, "f")
	r.a.Lookup(ctx, d, "tmp")
	if !r.draft(d, "tmp") {
		t.Fatal("no draft")
	}
	x, err := r.a.Lookup(ctx, d, "tmp")
	r.must(err)
	r.must(r.a.rename(ctx, x.Ino, d, "tmp", "f"))
	for n, c := range []*client.Client{r.a.Client, r.rem, r.s3} {
		if got, err := c.Inode(ctx, i.Ino); err != nil || got.Nlink() != 1 {
			t.Errorf("client %d has the old one as %+v, %v", n, got, err)
		}
		if got, err := c.Lookup(ctx, e, "other"); err != nil || got.Ino != i.Ino || got.Nlink() != 1 {
			t.Errorf("client %d has its other name as %+v, %v", n, got, err)
		}
		if got, err := c.Lookup(ctx, d, "f"); err != nil || got.Ino != x.Ino {
			t.Errorf("client %d finds %+v, %v", n, got, err)
		}
	}
}

// Answers are lost, and masters change. Each name is made once.
func TestLinksLostAnswers(t *testing.T) {
	c, cl, b := setup(t)
	ctx := t.Context()
	c.Fail = func(what string) error {
		if strings.HasPrefix(what, "after:command:") && rand.IntN(2) == 0 {
			return errors.New("the connection broke")
		}
		return nil
	}
	i, err := cl.Make(ctx, &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File})
	if err != nil {
		t.Fatal(err)
	}
	for n := range 60 {
		if n%10 == 0 {
			c.NewMaster()
		}
		name := fmt.Sprint("n", n)
		if x, err := cl.Link(ctx, i.Ino, b.Root, name); err != nil || x.Name != name || int(x.Nlink()) != n/2+2 {
			t.Fatalf("link: %+v, %v", x, err)
		}
		if n%2 == 0 {
			if err := cl.Remove(ctx, b.Root, name, false); err != nil {
				t.Fatal(err)
			}
		}
	}
}
