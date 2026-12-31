package clienttest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// remove takes a name away as a mount does.
func (h *holder) remove(ctx context.Context, dir uint64, name string, folder bool) error {
	if i, err := h.Lookup(ctx, dir, name); err == nil && h.IsDraft(i.Ino) {
		h.mu.Lock()
		f := h.files[i.Ino]
		h.mu.Unlock()
		if f != nil {
			f.mu.Lock()
			ok := !f.done && h.DropDraft(i.Ino)
			f.done = f.done || ok
			f.mu.Unlock()
			if ok {
				return nil
			}
		}
	}
	if h.RemoveSoon(ctx, dir, name, folder) {
		h.soon.Add(1)
		return nil
	}
	return h.Remove(ctx, dir, name, folder)
}

// removals holds the cluster's answer to all that is removed until it is closed.
func (r *rules) removals() (goOn chan struct{}) {
	goOn = make(chan struct{})
	r.hook(func(what string) error {
		if what == "command:remove-many" {
			<-goOn
		}
		return nil
	})
	return goOn
}

func (r *rules) gone(c *client.Client, dir uint64, name string) {
	r.Helper()
	if _, err := c.Lookup(r.Context(), dir, name); meta.CodeOf(err) != meta.NoEntry {
		r.Errorf("%s is still there: %v", name, err)
	}
}

// held makes a folder that a holds, with saved files in it.
func (r *rules) saved(name string) (dir uint64, file string) {
	r.Helper()
	dir = r.mkdir(r.a.Client, name)
	file = r.fill(dir, "f")
	r.must(r.a.saveAll(r.Context()))
	return dir, file
}

// What was removed in a held folder is gone here at once, and nobody else sees it
// after that: who asks waits.
func TestHoldRemove(t *testing.T) {
	r := newRules(t)
	d, name := r.saved("d")
	i, err := r.a.Lookup(t.Context(), d, name)
	r.must(err)
	goOn := r.removals()
	if !r.a.RemoveSoon(t.Context(), d, name, false) {
		t.Fatal("not removed here")
	}
	r.gone(r.a.Client, d, name)
	if x, err := r.a.Inode(t.Context(), i.Ino); err != nil || x.Nlink() != 0 {
		t.Errorf("open, it has %+v: %v", x, err)
	}
	if r.a.RemoveSoon(t.Context(), d, name, false) {
		t.Error("removed twice")
	}
	if r.draft(d, name) {
		t.Error("made anew before it is gone")
	}
	if !r.draft(d, "other") {
		t.Fatal("no draft")
	}
	if x, err := r.a.Lookup(t.Context(), d, "other"); err != nil || r.a.RenameDraft(x.Ino, d, name) {
		t.Error("renamed to it before it is gone:", err)
	}
	seen := make(chan error, 3)
	go func() { _, err := r.s3.Lookup(r.Context(), d, name); seen <- err }()
	go func() { seen <- r.a.SettleDir(r.Context(), d) }()
	go func() { seen <- r.a.SettleAll(r.Context()) }()
	select {
	case err := <-seen:
		t.Error("somebody didn't wait:", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(goOn)
	for range 3 {
		if err := <-seen; err != nil && meta.CodeOf(err) != meta.NoEntry {
			t.Error(err)
		}
	}
	r.gone(r.s3, d, name)
	r.gone(r.a.Client, d, name)
	for _, p := range r.c.Check() {
		t.Error(p)
	}
}

// A folder goes after what was in it, and one that isn't empty stays.
func TestHoldRemoveFolder(t *testing.T) {
	r := newRules(t)
	d, name := r.saved("d")
	r.fill(r.root, "x")
	r.must(r.a.saveAll(t.Context()))
	if r.a.RemoveSoon(t.Context(), r.root, "d", true) {
		t.Error("removed with files in it")
	}
	goOn := r.removals()
	l, err := r.a.ReadDir(t.Context(), d, "", 2000)
	r.must(err)
	for _, i := range l.List {
		if !r.a.RemoveSoon(t.Context(), d, i.Name, false) {
			t.Fatalf("%s not removed here", i.Name)
		}
	}
	if len(l.List) == 0 || !r.a.RemoveSoon(t.Context(), r.root, "d", true) {
		t.Fatal("the empty folder not removed here")
	}
	if r.draft(d, "in it") {
		t.Error("made a file in a folder that is gone")
	}
	close(goOn)
	r.gone(r.s3, r.root, "d")
	if _, err := r.s3.Lookup(t.Context(), d, name); meta.CodeOf(err) != meta.Stale {
		t.Error("the folder is still there:", err)
	}
	for _, p := range r.c.Check() {
		t.Error(p)
	}
}

// Whoever is cut off with something still to be removed doesn't remove what
// others changed since.
func TestHoldRemoveCutOff(t *testing.T) {
	r := newRules(t)
	d, name := r.saved("d")
	sub, err := r.a.Make(t.Context(), &meta.Make{Parent: d, Name: "sub", Kind: meta.Dir, Mode: 0755})
	r.must(err)
	r.fill(sub.Ino, "g")
	r.must(r.a.saveAll(t.Context()))
	l, err := r.a.ReadDir(t.Context(), sub.Ino, "", 2000)
	r.must(err)
	other := r.fill(d, "other")
	r.must(r.a.saveAll(t.Context()))
	i, err := r.a.Lookup(t.Context(), d, name)
	r.must(err)

	r.cut.Store(true)
	for _, x := range l.List {
		if !r.a.RemoveSoon(t.Context(), sub.Ino, x.Name, false) {
			t.Fatal("not removed here")
		}
	}
	if !r.a.RemoveSoon(t.Context(), d, "sub", true) || !r.a.RemoveSoon(t.Context(), d, name, false) || !r.a.RemoveSoon(t.Context(), d, other, false) {
		t.Fatal("not removed here")
	}
	eventually(t, "that the lease ends", func() bool { return r.a.Remembered(d) == nil })
	_, err = r.s3.WriteAt(t.Context(), i.Ino, []client.Span{{Data: []byte("theirs, saved")}}, 1)
	r.must(err)
	_, err = r.s3.Make(t.Context(), &meta.Make{Parent: sub.Ino, Name: "theirs", Kind: meta.File, Mode: 0644})
	r.must(err)
	r.cut.Store(false)
	r.must(r.a.SettleAll(t.Context()))
	if got, err := contentOf(t.Context(), r.s3, d, name); err != nil || got != "theirs, saved" {
		t.Errorf("the other's file has %q: %v", got, err)
	}
	if _, err := byPath(t.Context(), r.s3, d, "sub/theirs"); err != nil {
		t.Error("the other's new file is gone:", err)
	}
	r.gone(r.s3, d, other)
	if got, err := contentOf(t.Context(), r.a.Client, d, name); err != nil || got != "theirs, saved" {
		t.Errorf("here the other's file has %q: %v", got, err)
	}
}

// Answers get lost, and a write of its own is on its way: it is removed all the
// same, and once.
func TestHoldRemoveAgain(t *testing.T) {
	r := newRules(t)
	d, name := r.saved("d")
	i, err := r.a.Lookup(t.Context(), d, name)
	r.must(err)
	var asked atomic.Int64
	r.hook(func(what string) error {
		switch what {
		case "command:remove-many":
			if asked.Add(1) == 1 {
				// As by a write that was on its way when it was removed.
				r.c.Apply(meta.NewCommand("setattr", &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Mode: ptr(uint32(0600))}}))
			}
		case "after:command:remove-many":
			if asked.Load() == 2 {
				return errors.New("the answer is lost")
			}
		}
		return nil
	})
	if !r.a.RemoveSoon(t.Context(), d, name, false) {
		t.Fatal("not removed here")
	}
	r.must(r.a.SettleAll(t.Context()))
	r.hook(func(string) error { return nil })
	r.gone(r.s3, d, name)
	r.gone(r.a.Client, d, name)
	if asked.Load() < 2 {
		t.Error("asked", asked.Load(), "times")
	}
	_, err = r.a.create(t.Context(), d, name, []byte("draft "+name))
	r.must(err)
	r.seen(r.s3, d, name)
}

func ptr[T any](v T) *T { return &v }

// A tree is removed with few requests, most folders held before they are come to.
func TestHoldRemoveTree(t *testing.T) {
	r := newRules(t)
	const folders, files = 200, 5
	top := r.mkdir(r.s3, "top")
	for n := range folders {
		d, err := r.s3.Make(t.Context(), &meta.Make{Parent: top, Name: fmt.Sprint("d", n), Kind: meta.Dir, Mode: 0755})
		r.must(err)
		for k := range files {
			_, err := r.s3.Make(t.Context(), &meta.Make{Parent: d.Ino, Name: fmt.Sprint("f", k), Kind: meta.File, Mode: 0644})
			r.must(err)
		}
	}
	var one, many, holds atomic.Int64
	r.hook(func(what string) error {
		switch what {
		case "command:remove":
			one.Add(1)
		case "command:remove-many":
			many.Add(1)
			time.Sleep(time.Millisecond)
		case "command:hold":
			holds.Add(1)
		}
		return nil
	})
	var clear func(dir uint64)
	clear = func(dir uint64) {
		l, err := r.a.ReadDir(t.Context(), dir, "", 2000)
		r.must(err)
		for _, i := range l.List {
			if i.Kind == meta.Dir {
				clear(i.Ino)
			}
			r.must(r.a.remove(t.Context(), dir, i.Name, i.Kind == meta.Dir))
		}
	}
	clear(r.root)
	r.must(r.a.SettleAll(t.Context()))
	t.Logf("%d alone, %d batches, %d holds", one.Load(), many.Load(), holds.Load())
	if one.Load() > 60 || many.Load() > folders*files/2 || holds.Load() < folders*3/4 {
		t.Error("most weren't removed together")
	}
	r.gone(r.s3, r.root, "top")
	for _, p := range r.c.Check() {
		if !strings.Contains(p, "space") {
			t.Error(p)
		}
	}
}

// Many removed files are cleared away in one entry, those that are due, and no
// more of their content than one entry may change.
func TestPurgeMany(t *testing.T) {
	c, cl, b := setup(t)
	now := time.Now()
	c.Now = func() time.Time { return now }
	var inos []uint64
	for n := range 5 {
		i := put(t, cl, b, fmt.Sprint("f", n), random(400*4096))
		inos = append(inos, i.Ino)
	}
	purge := func() {
		t.Helper()
		if r, err := c.Apply(meta.NewCommand("purge", &meta.Purge{Ino: inos[0], Also: inos[1:]})); err != nil || r.Err != nil {
			t.Fatal(err, r.Err)
		}
	}
	left := func() (n int) {
		c.State.View(func(v *meta.View) error { n = len(v.ToPurge(now.UnixNano(), 100)); return nil })
		return n
	}
	for n := range 4 {
		if err := cl.RemoveObject(t.Context(), &meta.RemoveObject{Bucket: b.Name, Path: fmt.Sprint("f", n)}); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(2 * time.Hour)
	if left() != 4 {
		t.Fatal(left(), "to purge")
	}
	for try := 0; left() > 0; try++ {
		if try == 1 && left() == 0 || try > 3 {
			t.Fatalf("%d left after %d", left(), try)
		}
		purge()
	}
	if i, err := cl.Path(t.Context(), b.Name, "f4"); err != nil || i.Ino != inos[4] {
		t.Error("the one that wasn't removed:", err)
	}
	for _, p := range c.Check() {
		t.Error(p)
	}
}

// The master looks for files to clear away no sooner than one can be due, so
// what it is told of that must never be too late.
func TestPurgingUntil(t *testing.T) {
	c, cl, b := setup(t)
	now := time.Now()
	c.Now = func() time.Time { return now }
	look := func() (n int, until time.Time) {
		c.State.View(func(v *meta.View) error {
			l, u := v.Purging(now.UnixNano(), 100)
			n, until = len(l), time.Unix(0, u)
			return nil
		})
		return n, until
	}
	n, none := look()
	if n != 0 || !none.After(now) {
		t.Fatalf("with nothing removed: %d, until %v", n, none.Sub(now))
	}
	keep := none.Sub(now) // the least that any is kept
	for n := range 3 {
		path := fmt.Sprint("f", n)
		put(t, cl, b, path, random(4096))
		if err := cl.RemoveObject(t.Context(), &meta.RemoveObject{Bucket: b.Name, Path: path}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(10 * time.Second)
	}
	n, until := look()
	if n != 0 || until.After(now.Add(keep-30*time.Second)) || until.Before(now) {
		t.Fatalf("%d are due, until %v", n, until.Sub(now))
	}
	now = until.Add(-time.Nanosecond)
	if n, _ := look(); n != 0 {
		t.Fatal(n, "are due before")
	}
	now = until.Add(time.Second)
	if n, _ := look(); n != 1 {
		t.Fatal(n, "are due then, not the first")
	}
}
