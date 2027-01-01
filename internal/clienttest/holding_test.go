package clienttest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// holder is a client that makes drafts, as a mount does, with what it has to
// keep of them.
type holder struct {
	*client.Client
	mu    sync.Mutex
	files map[uint64]*draftFile
	made  atomic.Int64
	dirs  atomic.Int64 // folders made as drafts
	soon  atomic.Int64 // removed here first
}

type draftFile struct {
	mu   sync.Mutex
	data []byte
	done bool
}

func (c *Cluster) holder(name string, max int) *holder { return holderOf(c, name, max) }

func holderOf(c client.Cluster, name string, max int) *holder {
	h := &holder{files: map[uint64]*draftFile{}}
	h.Client = client.New(client.Config{Cluster: c, Gateway: name, Kind: "test", Patience: 10 * time.Second, Remember: int64(max) * 250, Settle: h.settle})
	return h
}

func (h *holder) settle(ctx context.Context, ino uint64) error {
	h.mu.Lock()
	f := h.files[ino]
	h.mu.Unlock()
	if f == nil {
		if !h.IsDraft(ino) {
			return nil // saved meanwhile
		}
		return errors.New("a draft nobody made")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return h.save(ctx, ino, f)
}

// save is with f.mu held.
func (h *holder) save(ctx context.Context, ino uint64, f *draftFile) error {
	if f.done {
		return nil
	}
	_, err := h.SaveDraft(ctx, ino, []client.Span{{Data: f.data}}, 1, nil)
	f.done = !h.IsDraft(ino)
	return err
}

// saveAll saves the drafts there are now, some at once.
func (h *holder) saveAll(ctx context.Context) (failed error) {
	h.mu.Lock()
	l := maps.Clone(h.files)
	h.mu.Unlock()
	slots := make(chan struct{}, 32)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for ino, f := range l {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			f.mu.Lock()
			defer f.mu.Unlock()
			err := h.save(ctx, ino, f)
			if f.done {
				h.mu.Lock()
				delete(h.files, ino)
				h.mu.Unlock()
			} else if err != nil {
				mu.Lock()
				failed = err
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return failed
}

// background saves drafts as a mount does, until stop, and keeps them few.
func (h *holder) background(ctx context.Context, stop time.Time) {
	for time.Now().Before(stop) {
		h.saveAll(ctx)
		time.Sleep(time.Duration(rand.IntN(30)) * time.Millisecond)
	}
}

func (h *holder) few(stop time.Time) {
	for time.Now().Before(stop) {
		h.mu.Lock()
		n := len(h.files)
		h.mu.Unlock()
		if n < 500 {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// create makes a file with content, as a draft if it can.
func (h *holder) create(ctx context.Context, dir uint64, name string, data []byte) (uint64, error) {
	h.mu.Lock() // so that settle finds it
	r := &meta.Make{Parent: dir, Name: name, Kind: meta.File, Mode: 0644}
	if i := h.Draft(r); i != nil {
		h.files[i.Ino] = &draftFile{data: data}
		h.mu.Unlock()
		h.made.Add(1)
		return i.Ino, nil
	}
	h.mu.Unlock()
	i, err := h.Make(ctx, r)
	if err != nil {
		return 0, err
	}
	_, err = h.WriteAt(ctx, i.Ino, []client.Span{{Data: data}}, 1)
	return i.Ino, err
}

func (h *holder) rename(ctx context.Context, ino, dir uint64, from, to string) error {
	h.mu.Lock()
	f := h.files[ino]
	h.mu.Unlock()
	if f != nil {
		f.mu.Lock()
		ok := !f.done && h.RenameDraft(ino, dir, to)
		f.mu.Unlock()
		if ok {
			return nil
		}
	}
	_, err := h.Rename(ctx, &meta.Rename{FromParent: dir, FromName: from, ToParent: dir, ToName: to})
	return err
}

// settleSome saves all, so that the next is removed from the cluster. What fails
// is removed all the same.
func (h *holder) settleSome(ctx context.Context) { h.saveAll(ctx) }

func byPath(ctx context.Context, c *client.Client, dir uint64, path string) (*meta.Inode, error) {
	var i *meta.Inode
	for n := range strings.SplitSeq(path, "/") {
		var err error
		if i, err = c.Lookup(ctx, dir, n); err != nil {
			return nil, fmt.Errorf("%s of %s: %w", n, path, err)
		}
		dir = i.Ino
	}
	return i, nil
}

func contentOf(ctx context.Context, c *client.Client, dir uint64, name string) (string, error) {
	i, err := c.Lookup(ctx, dir, name)
	if err != nil {
		return "", err
	}
	b := make([]byte, 200)
	n, _, err := c.ReadAt(ctx, i.Ino, b, 0)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return string(b[:n]), err
}

// Whatever one client made in a folder it holds, all others see as soon as it
// was made, by every way of looking. Two that make the same name never both
// succeed.
func TestHolding(t *testing.T) {
	c, err := New(t.TempDir(), 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Fail = func(what string) error {
		if n := rand.IntN(100); n < 5 && what != "watch" {
			time.Sleep(time.Duration(rand.IntN(3000)) * time.Microsecond)
		} else if n == 5 && !strings.Contains(what, "watch") && rand.IntN(5) == 0 {
			return errors.New("lost")
		}
		return nil
	}
	ctx := t.Context()
	a, b := c.holder("a", 100_000), c.holder("b", 100_000)
	plain, rem := c.Client("s3"), c.remembering("nfs", 100_000)
	for _, x := range []interface{ Close() error }{a, b, plain, rem} {
		defer x.Close()
	}
	k, err := a.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	var dirs []uint64
	for n := range 3 {
		h := []*holder{a, b}[n%2]
		i, err := h.Make(ctx, &meta.Make{Parent: k.Root, Name: fmt.Sprint("d", n), Kind: meta.Dir, Mode: 0755})
		if err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, i.Ino)
	}
	// seen checks what one client sees: one that asks the masters at once, and one
	// that goes by its memory a moment later.
	seen := func(who *client.Client, fn func() error) {
		err := fn()
		for end := time.Now().Add(300 * time.Millisecond); err != nil && who != plain && time.Now().Before(end); err = fn() {
			time.Sleep(time.Millisecond)
		}
		if err != nil {
			t.Error(err)
		}
	}
	var looked, both, won, replaced atomic.Int64
	stop := time.Now().Add(6 * time.Second)
	var wg sync.WaitGroup
	wg.Go(func() { a.background(ctx, stop) })
	wg.Go(func() { b.background(ctx, stop) })
	for w := range 6 {
		h := []*holder{a, b}[w%2]
		wg.Go(func() {
			own, path := uint64(0), ""
			last := map[uint64]string{} // by folder: a file this one made there
			for n := 0; time.Now().Before(stop) && !t.Failed(); n++ {
				if n%25 == 0 { // most are made in new folders, as when a tree is copied
					was := path
					path = fmt.Sprintf("w%d-%d", w, n)
					in := k.Root
					if n%125 > 0 { // in the last one
						path, in = was+"/"+path, own
					}
					var err error
					if own, err = h.mkdir(ctx, in, path[strings.LastIndex(path, "/")+1:]); err != nil {
						t.Errorf("mkdir: %v", err)
						return
					}
				}
				if n%25 == 20 { // as rsync does at the end
					at, mode := int64(n)<<20+int64(w), uint32(0775)
					set := &meta.Attrs{Mode: &mode, Mtime: &at}
					if h.SetSoon(own, set) == nil {
						if _, err := h.SetAttr(ctx, &meta.SetAttr{Ino: own, Attrs: *set}); err != nil {
							t.Errorf("setattr: %v", err)
							return
						}
					}
					if rand.IntN(2) == 0 {
						time.Sleep(time.Duration(rand.IntN(300)) * time.Millisecond)
					}
					for _, who := range []*client.Client{plain, h.Client, rem} {
						seen(who, func() error {
							if i, err := byPath(ctx, who, k.Root, path); err != nil || i.Mode != 0775 || i.Mtime != at {
								return fmt.Errorf("the folder is %+v, not of %d: %w", i, at, err)
							}
							return nil
						})
					}
				}
				dir, in := own, path
				if rand.IntN(10) == 0 {
					dn := rand.IntN(len(dirs))
					dir, in = dirs[dn], fmt.Sprint("d", dn)
				}
				h.few(stop)
				tmp, name := fmt.Sprintf(".t%d-%d", w, n), fmt.Sprintf("f%d-%d", w, n)
				want := fmt.Sprint("content of ", name)
				over := last[dir] != "" && rand.IntN(3) == 0 // as when a tree is copied again
				if over {
					name = last[dir]
				}
				last[dir] = name
				ino, err := h.create(ctx, dir, tmp, []byte(want))
				if err != nil {
					t.Errorf("create: %v", err)
					return
				}
				if err := h.rename(ctx, ino, dir, tmp, name); err != nil {
					t.Errorf("rename: %v", err)
					return
				}
				if over && h.IsDraft(ino) {
					replaced.Add(1)
				}
				if rand.IntN(12) > 0 {
					continue // so that some stay drafts for a while
				}
				if rand.IntN(3) == 0 {
					delete(last, dir)
					h.settleSome(ctx)
					if err := h.remove(ctx, dir, name, false); err != nil {
						t.Errorf("remove: %v", err)
						return
					}
					for _, who := range []*client.Client{h.Client, []*client.Client{plain, rem, a.Client, b.Client}[rand.IntN(4)]} {
						seen(who, func() error {
							if _, err := who.Lookup(ctx, dir, name); meta.CodeOf(err) != meta.NoEntry {
								return fmt.Errorf("%s was removed and is there: %v", name, err)
							}
							return nil
						})
					}
					continue
				}
				who := []*client.Client{plain, rem, a.Client, b.Client}[rand.IntN(4)]
				looked.Add(1)
				// Others can't know its number before they saw the folder.
				seen(who, func() error {
					if i, err := byPath(ctx, who, k.Root, in); err != nil || i.Ino != dir {
						return fmt.Errorf("%s is %+v: %w", in, i, err)
					}
					return nil
				})
				switch rand.IntN(5) {
				case 0, 1:
					seen(who, func() error {
						if got, err := contentOf(ctx, who, dir, name); err != nil || got != want {
							return fmt.Errorf("%s has %q: %w", name, got, err)
						}
						return nil
					})
				case 2:
					seen(who, func() error {
						if i, err := who.Lookup(ctx, dir, tmp); meta.CodeOf(err) != meta.NoEntry {
							return fmt.Errorf("the old name is still there: %v %v", i, err)
						}
						return nil
					})
				case 3:
					seen(who, func() error {
						for after := ""; ; {
							p, err := who.ReadDir(ctx, dir, after, 2000)
							if err != nil {
								return fmt.Errorf("readdir: %w", err)
							}
							for _, i := range p.List {
								after = i.EntryKey()
								if i.Name == name && i.Size == uint64(len(want)) {
									return nil
								}
							}
							if !p.More {
								return fmt.Errorf("%s isn't listed as it is", name)
							}
						}
					})
				case 4:
					l, err := plain.List(ctx, &meta.QList{Bucket: "demo", Prefix: in + "/" + name, Max: 10})
					if err != nil || !strings.Contains(fmt.Sprintf("%+v", *l), name) {
						t.Errorf("%s isn't among the objects: %v", name, err)
					}
				}
			}
		})
	}
	wg.Go(func() { // the same name from both at once
		for n := 0; time.Now().Before(stop) && !t.Failed(); n++ {
			dir, name := dirs[rand.IntN(len(dirs))], fmt.Sprint("lock", n)
			var ok atomic.Int64
			var two sync.WaitGroup
			for _, h := range []*holder{a, b} {
				two.Go(func() {
					if _, err := h.create(ctx, dir, name, []byte("x")); err == nil {
						ok.Add(1)
					} else if meta.CodeOf(err) != meta.Exists {
						t.Errorf("exclusive create: %v", err)
					}
				})
			}
			two.Wait()
			both.Add(1)
			if ok.Load() == 1 {
				won.Add(1)
			} else {
				t.Errorf("%d made %s", ok.Load(), name)
			}
		}
	})
	wg.Wait()
	t.Logf("%d and %d drafts, %d looks, %d of %d races with one winner", a.made.Load(), b.made.Load(), looked.Load(), won.Load(), both.Load())
	if t.Logf("%d replaced others as drafts", replaced.Load()); replaced.Load() < 50 {
		t.Error("hardly any drafts replaced others")
	}
	t.Logf("%d and %d folders as drafts, %d and %d files removed here first", a.dirs.Load(), b.dirs.Load(), a.soon.Load(), b.soon.Load())
	if a.soon.Load()+b.soon.Load() < 20 {
		t.Error("hardly any were removed here first")
	}
	if a.made.Load() < 200 || b.made.Load() < 200 || a.dirs.Load()+b.dirs.Load() < 10 {
		t.Error("hardly any drafts were made")
	}
	for _, p := range c.Check() {
		t.Error(p)
	}
}

// With other masters taking over, and clients cut off for longer than their
// lease, nothing that was made is lost, and what is saved is never wrong.
func TestHoldingLapses(t *testing.T) {
	c, err := New(t.TempDir(), 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var quiet atomic.Int64
	c.Fail = func(what string) error {
		if what == "watch" && quiet.Load() > int64(watch.Now()) || rand.IntN(300) == 0 {
			return errors.New("no answer")
		}
		return nil
	}
	ctx := t.Context()
	cl := []*holder{c.holder("a", 100_000), c.holder("b", 300)}
	k, err := cl[0].CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	d, err := cl[0].Make(ctx, &meta.Make{Parent: k.Root, Name: "d", Kind: meta.Dir, Mode: 0755})
	if err != nil {
		t.Fatal(err)
	}
	stop := time.Now().Add(8 * time.Second)
	var wg sync.WaitGroup
	wg.Go(func() {
		for time.Now().Before(stop) {
			time.Sleep(time.Duration(rand.IntN(1500)) * time.Millisecond)
			if rand.IntN(2) == 0 {
				quiet.Store(int64(watch.Now() + time.Duration(rand.IntN(2000))*time.Millisecond))
			} else {
				c.NewMaster()
			}
		}
	})
	wg.Go(func() { cl[0].background(ctx, stop) })
	wg.Go(func() { cl[1].background(ctx, stop) })
	var mu sync.Mutex
	type place struct {
		dir  uint64
		name string
	}
	made := map[place]bool{}
	for w := range 6 {
		h := cl[w%2]
		wg.Go(func() {
			dir := d.Ino
			for n := 0; time.Now().Before(stop) && !t.Failed(); n++ {
				if n%100 == 0 {
					in := d.Ino
					if n%300 > 0 { // some deep
						in = dir
					}
					var err error
					if dir, err = h.mkdir(ctx, in, fmt.Sprintf("w%d-%d", w, n)); err != nil {
						t.Errorf("mkdir: %v", err)
						return
					}
				}
				h.few(stop)
				name := fmt.Sprintf("f%d-%d", w, n)
				ino, err := h.create(ctx, dir, name+".tmp", []byte(name))
				if err != nil {
					t.Errorf("create %s: %v", name, err)
					return
				}
				if err := h.rename(ctx, ino, dir, name+".tmp", name); err != nil {
					t.Errorf("rename %s: %v", name, err)
					return
				}
				keep := true
				if n%7 == 0 { // some don't stay
					if n%2 == 0 {
						h.settleSome(ctx)
					}
					if err := h.remove(ctx, dir, name, false); err != nil {
						t.Errorf("remove %s: %v", name, err)
						return
					}
					keep = false
				}
				mu.Lock()
				made[place{dir, name}] = keep
				mu.Unlock()
				if n%20 == 0 {
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
	wg.Wait()
	quiet.Store(0)
	for n, h := range cl {
		var err error
		for range 5 { // some requests fail
			if err = h.saveAll(ctx); err == nil {
				break
			}
		}
		if err != nil {
			t.Errorf("saving the rest of %d: %v", n, err)
		}
		if err := h.SettleAll(ctx); err != nil {
			t.Errorf("the rest of %d: %v", n, err)
		}
	}
	t.Logf("%d files, %d and %d as drafts, and %d and %d folders", len(made), cl[0].made.Load(), cl[1].made.Load(), cl[0].dirs.Load(), cl[1].dirs.Load())
	x := c.Client("check")
	defer x.Close()
	bad := 0
	if cl[0].made.Load() < 200 {
		t.Error("hardly any drafts were made")
	}
	for f, there := range made {
		if !there {
			if _, err := x.Lookup(ctx, f.dir, f.name); meta.CodeOf(err) != meta.NoEntry && bad < 10 {
				bad++
				t.Errorf("%s was removed and is there: %v", f.name, err)
			}
			continue
		}
		if got, err := contentOf(ctx, x, f.dir, f.name); (err != nil || got != f.name) && bad < 10 {
			bad++
			t.Errorf("%s has %q: %v", f.name, got, err)
		}
	}
	for _, h := range cl {
		h.Close()
	}
	for _, p := range c.Check() {
		t.Error(p)
	}
}
