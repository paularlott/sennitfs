package clienttest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

const holdAfter = 3 // as in package client

// rules is a cluster with a client a that can hold folders, one that remembers,
// and one that does neither. on is asked at every step of a request.
type rules struct {
	*testing.T
	c       *Cluster
	a       *holder
	rem, s3 *client.Client
	root    uint64
	on      atomic.Pointer[func(string) error]
	cut     atomic.Bool // a has no master
	refills int
}

// cutOff is the cluster for a client that can lose its masters.
type cutOff struct {
	*Cluster
	cut *atomic.Bool
}

func (c cutOff) Command(ctx context.Context, x *meta.Command) (*meta.Reply, error) {
	if c.cut.Load() {
		return nil, errors.New("cut off")
	}
	return c.Cluster.Command(ctx, x)
}

func (c cutOff) Query(ctx context.Context, x *meta.Query) (*meta.Answer, error) {
	if c.cut.Load() {
		return nil, errors.New("cut off")
	}
	return c.Cluster.Query(ctx, x)
}

func (c cutOff) Watch(ctx context.Context, x *meta.Watch) (*meta.Watched, error) {
	if c.cut.Load() {
		return nil, errors.New("cut off")
	}
	return c.Cluster.Watch(ctx, x)
}

func newRules(t *testing.T) *rules {
	t.Parallel()
	c, err := New(t.TempDir(), 1, 4096)
	if err != nil {
		t.Fatal(err)
	}
	r := &rules{T: t, c: c}
	c.Fail = func(what string) error {
		if f := r.on.Load(); f != nil {
			return (*f)(what)
		}
		return nil
	}
	// More than any test fills: a folder that memory has no room for gets no drafts.
	r.a, r.rem, r.s3 = holderOf(cutOff{c, &r.cut}, "a", 10_000), c.remembering("rem", 1000), c.Client("s3")
	t.Cleanup(func() {
		r.on.Store(nil)
		r.cut.Store(false)
		r.a.saveAll(context.Background())
		r.a.Close()
		r.rem.Close()
		r.s3.Close()
		c.Close()
	})
	b, err := r.a.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 1})
	r.must(err)
	r.root = b.Root
	return r
}

func (r *rules) must(err error) {
	r.Helper()
	if err != nil {
		r.Fatal(err)
	}
}

func (r *rules) hook(f func(string) error) { r.on.Store(&f) }

func (r *rules) mkdir(c *client.Client, name string) uint64 {
	r.Helper()
	i, err := c.Make(r.Context(), &meta.Make{Parent: r.root, Name: name, Kind: meta.Dir, Mode: 0755})
	r.must(err)
	return i.Ino
}

// draft makes one in a folder, and says whether it could.
func (r *rules) draft(dir uint64, name string) bool {
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	i := r.a.Draft(&meta.Make{Parent: dir, Name: name, Kind: meta.File, Mode: 0644})
	if i == nil {
		return false
	}
	r.a.files[i.Ino] = &draftFile{data: []byte("draft " + name)}
	return true
}

// fill makes files in a folder until they are drafts, and names the first.
func (r *rules) fill(dir uint64, name string) string {
	r.Helper()
	for n := range 400 {
		x := fmt.Sprint(name, n)
		r.a.Lookup(r.Context(), dir, x) // as the kernel does
		if r.draft(dir, x) {
			return x
		}
		_, err := r.a.Make(r.Context(), &meta.Make{Parent: dir, Name: x, Kind: meta.File, Mode: 0644})
		r.must(err)
		time.Sleep(10 * time.Millisecond)
	}
	r.Fatal("the folder was never held")
	return ""
}

// seen checks that a client finds a draft that a made.
func (r *rules) seen(c *client.Client, dir uint64, name string) {
	r.Helper()
	if got, err := contentOf(r.Context(), c, dir, name); err != nil || got != "draft "+name {
		r.Errorf("%s has %q: %v", name, got, err)
	}
}

func (r *rules) list(c *client.Client, dir uint64) {
	r.Helper()
	_, err := c.ReadDir(r.Context(), dir, "", 2000)
	r.must(err)
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 500 {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("never: ", what)
}

// Who knew a folder before it was held forgets it.
func TestHoldForgotten(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.s3, "d")
	r.rem.Inode(r.Context(), r.root)
	time.Sleep(300 * time.Millisecond) // it has its lease
	r.fill(r.mkdir(r.a.Client, "other"), "x")
	var asked atomic.Bool
	r.hook(func(what string) error {
		if what == "command:hold" && asked.CompareAndSwap(false, true) {
			// Nothing in it changes any more after this.
			time.Sleep(50 * time.Millisecond)
			r.rem.Inode(r.Context(), d)
			r.list(r.rem, d)
		}
		return nil
	})
	for n := range holdAfter {
		_, err := r.a.Make(r.Context(), &meta.Make{Parent: d, Name: fmt.Sprint("x", n), Kind: meta.File, Mode: 0644})
		r.must(err)
	}
	eventually(t, "a draft", func() bool { return r.draft(d, "new") })
	at := int64(1_000_000_000)
	if r.a.SetSoon(d, &meta.Attrs{Mtime: &at}) == nil {
		t.Fatal("not taken")
	}
	r.dirIs(r.rem, d, 0755, at) // not what it knew
	r.seen(r.rem, d, "new")
}

// An answer from before a folder was held, that arrives after, isn't kept.
func TestHoldLateAnswer(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.s3, "d")
	r.rem.Inode(r.Context(), r.root)
	time.Sleep(300 * time.Millisecond) // it has its lease
	r.fill(r.mkdir(r.a.Client, "other"), "x")
	goOn, waits, done := make(chan struct{}), make(chan struct{}, 2), make(chan error, 2)
	var inode, lookup, asked atomic.Bool
	r.hook(func(what string) error {
		switch {
		case what == "after:query:lookup" && asked.Load() && lookup.CompareAndSwap(false, true),
			what == "after:query:inode" && asked.Load() && inode.CompareAndSwap(false, true):
			waits <- struct{}{}
			<-goOn
		case what == "command:hold" && asked.CompareAndSwap(false, true):
			// Nothing in it changes any more after this.
			time.Sleep(50 * time.Millisecond)
			go func() {
				_, err := r.rem.Inode(r.Context(), d)
				done <- err
			}()
			go func() {
				if _, err := r.rem.Lookup(r.Context(), d, "late"); meta.CodeOf(err) != meta.NoEntry {
					done <- fmt.Errorf("there already: %v", err)
					return
				}
				done <- nil
			}()
			<-waits
			<-waits
		}
		return nil
	})
	for n := range holdAfter {
		_, err := r.a.Make(r.Context(), &meta.Make{Parent: d, Name: fmt.Sprint("x", n), Kind: meta.File, Mode: 0644})
		r.must(err)
	}
	eventually(t, "a draft", func() bool { return r.draft(d, "first") })
	time.Sleep(50 * time.Millisecond)
	close(goOn)
	r.must(<-done)
	r.must(<-done)
	if !r.draft(d, "late") {
		t.Fatal("no draft")
	}
	r.seen(r.rem, d, "late")
}

// A folder isn't held before changes by others that didn't notice are made.
func TestHoldWaitsForChanges(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.s3, "d")
	first, waits, goOn := atomic.Bool{}, make(chan struct{}), make(chan struct{})
	r.hook(func(what string) error {
		if what == "apply:make" && first.CompareAndSwap(false, true) {
			close(waits)
			<-goOn
		}
		return nil
	})
	done := make(chan error)
	go func() {
		_, err := r.s3.Make(r.Context(), &meta.Make{Parent: d, Name: "one", Kind: meta.File, Mode: 0600})
		done <- err
	}()
	<-waits
	drafted := false
	for n := 0; n < 60 && !drafted; n++ {
		_, err := r.a.Make(r.Context(), &meta.Make{Parent: d, Name: fmt.Sprint("x", n), Kind: meta.File})
		r.must(err)
		time.Sleep(10 * time.Millisecond)
		drafted = r.draft(d, "one")
	}
	close(goOn)
	err := <-done
	if drafted && err == nil {
		t.Error("both made it")
	}
	if !drafted && err != nil {
		t.Error(err)
	}
}

// One that was cut off for longer than its lease makes no more drafts. What it
// had made is kept, under another name if that was taken.
func TestHoldCutOff(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.a.Client, "d")
	r.fill(d, "w")
	r.must(r.a.saveAll(t.Context()))
	r.a.Lookup(t.Context(), d, "both")
	if !r.draft(d, "both") {
		t.Fatal("no draft")
	}
	r.cut.Store(true)
	a := r.a.Client
	eventually(t, "that the lease ends", func() bool { return a.Remembered(d) == nil })
	if r.draft(d, "more") {
		t.Error("a draft without a lease")
	}
	i, err := r.s3.Make(r.Context(), &meta.Make{Parent: d, Name: "both", Kind: meta.File, Mode: 0644})
	r.must(err)
	_, err = r.s3.WriteAt(r.Context(), i.Ino, []client.Span{{Data: []byte("theirs")}}, 1)
	r.must(err)
	r.cut.Store(false)
	r.must(r.a.saveAll(r.Context()))
	if got, err := contentOf(r.Context(), r.s3, d, "both"); err != nil || got != "theirs" {
		t.Errorf("the other's file has %q: %v", got, err)
	}
	p, err := r.s3.ReadDir(r.Context(), d, "", 100)
	r.must(err)
	kept := false
	for _, i := range p.List {
		if i.Name != "both" {
			got, _ := contentOf(r.Context(), r.s3, d, i.Name)
			kept = kept || got == "draft both"
		}
	}
	if !kept {
		t.Error("what was made while cut off is lost")
	}
}

// While a folder is given back, nothing more is made in it here.
func TestHoldGivingBack(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.a.Client, "d")
	r.fill(d, "w")
	r.must(r.a.saveAll(t.Context()))
	r.a.Lookup(t.Context(), d, "first")
	if !r.draft(d, "first") {
		t.Fatal("no draft")
	}
	first, waits, goOn := atomic.Bool{}, make(chan struct{}), make(chan struct{})
	r.hook(func(what string) error {
		if what == "command:make" && first.CompareAndSwap(false, true) {
			close(waits)
			<-goOn
		}
		return nil
	})
	done := make(chan error)
	go func() {
		got, err := contentOf(r.Context(), r.s3, d, "first")
		if err == nil && got != "draft first" {
			err = errors.New(got)
		}
		done <- err
	}()
	<-waits
	if r.draft(d, "second") {
		t.Error("a draft in a folder that is given back")
	}
	select {
	case err := <-done:
		t.Error("answered before it was handed over", err)
	default:
	}
	close(goOn)
	r.must(<-done)
}

// Making what another has as a draft fails, and so does removing its folder.
func TestHoldInTheWay(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.a.Client, "d")
	r.fill(d, "w")
	r.must(r.a.saveAll(t.Context()))
	for n, c := range []*client.Client{r.s3, r.rem} {
		name := fmt.Sprint("n", n)
		eventually(t, "a draft", func() bool {
			r.a.Lookup(t.Context(), d, name)
			if r.draft(d, name) {
				return true
			}
			r.fill(d, fmt.Sprint("again", n, time.Now().UnixNano()))
			return false
		})
		if _, err := c.Make(t.Context(), &meta.Make{Parent: d, Name: name, Kind: meta.File}); meta.CodeOf(err) != meta.Exists {
			t.Error("made what was there already:", err)
		}
		r.seen(c, d, name)
	}
	e := r.mkdir(r.a.Client, "e")
	if !r.draft(e, "in") {
		t.Fatal("no draft in a folder made here")
	}
	if err := r.s3.Remove(t.Context(), r.root, "e", true); meta.CodeOf(err) != meta.NotEmpty {
		t.Error("removed a folder with a draft in it:", err)
	}
}

// One that is back after its lease was over doesn't hold what it held: others
// may know the folder by now.
func TestHoldNotClaimedLate(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.a.Client, "d")
	r.fill(d, "w")
	r.must(r.a.saveAll(t.Context()))
	r.cut.Store(true)
	eventually(t, "that the lease ends", func() bool { return r.a.Remembered(d) == nil })
	r.rem.Inode(t.Context(), d)
	time.Sleep(300 * time.Millisecond)
	r.list(r.rem, d) // knows all of it now
	r.rem.Inode(t.Context(), d)
	r.cut.Store(false)
	drafted := false
	for range 50 {
		r.list(r.a.Client, d)
		r.a.Inode(t.Context(), d)
		if drafted = r.draft(d, "new"); drafted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !drafted {
		if r.rem.Remembered(d) == nil {
			t.Error("the other forgot the folder by itself: this shows nothing")
		}
		return
	}
	r.seen(r.rem, d, "new")
}

func (r *rules) dirIs(c *client.Client, dir uint64, mode uint32, mtime int64) {
	r.Helper()
	if i, err := c.Inode(r.Context(), dir); err != nil || i.Mode != mode || i.Mtime != mtime {
		r.Errorf("the folder is %+v, not %o %d: %v", i, mode, mtime, err)
	}
}

// What is set of a held folder waits here, and everybody sees it. A time set is
// the folder's until something is made in it.
func TestHoldFolderAttributes(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.a.Client, "d")
	r.fill(d, "w")
	r.a.Lookup(t.Context(), d, "x")
	ptr := func(m uint32) *uint32 { return &m }
	for n, c := range []*client.Client{r.a.Client, r.s3, r.rem} {
		name := fmt.Sprint("x", n)
		e := r.mkdir(r.a.Client, name)
		if !r.draft(e, "before") {
			t.Fatal("no draft")
		}
		at := int64(1000 + n)
		if r.a.SetSoon(e, &meta.Attrs{UID: ptr(12), GID: ptr(34)}) == nil || r.a.SetSoon(e, &meta.Attrs{Mode: ptr(0775), Mtime: &at}) == nil {
			t.Fatal("not taken")
		}
		if r.a.SetSoon(e, &meta.Attrs{Mode: ptr(0700)}) != nil {
			t.Error("taking a permission away waited")
		}
		r.dirIs(c, e, 0775, at)
		if i, _ := c.Lookup(t.Context(), r.root, name); i.Mode != 0775 || i.UID != 12 || i.GID != 34 {
			t.Errorf("looked up as %+v", i)
		}
		r.seen(c, e, "before")
		r.dirIs(c, e, 0775, at)

		// Made after the time was set.
		f := r.mkdir(r.a.Client, name+"f")
		if r.a.SetSoon(f, &meta.Attrs{Mode: ptr(0777), Mtime: &at}) == nil || !r.draft(f, "after") {
			t.Fatal("not taken")
		}
		if i, err := c.Inode(t.Context(), f); err != nil || i.Mtime == at || i.Mode != 0777 {
			t.Errorf("the time is from before a file was made: %+v %v", i, err)
		}
		g := r.mkdir(r.a.Client, name+"g")
		if r.a.SetSoon(g, &meta.Attrs{Mtime: &at}) == nil {
			t.Fatal("not taken")
		}
		_, err := r.a.Make(t.Context(), &meta.Make{Parent: g, Name: "sub", Kind: meta.Dir, Mode: 0755})
		r.must(err)
		if i, err := c.Inode(t.Context(), g); err != nil || i.Mtime == at {
			t.Errorf("the time is from before a folder was made: %+v %v", i, err)
		}
		// The time is saved by itself, and a file made before it isn't later.
		k := r.mkdir(r.a.Client, name+"k")
		if !r.draft(k, "before") || r.a.SetSoon(k, &meta.Attrs{Mtime: &at}) == nil {
			t.Fatal("not taken")
		}
		time.Sleep(400 * time.Millisecond)
		r.must(r.a.saveAll(t.Context()))
		r.dirIs(c, k, 0755, at)
		// And by themselves, without anybody asking.
		h := r.mkdir(r.a.Client, name+"h")
		if r.a.SetSoon(h, &meta.Attrs{Mtime: &at}) == nil {
			t.Fatal("not taken")
		}
		eventually(t, "saved by itself", func() (ok bool) {
			r.must(r.c.State.View(func(v *meta.View) error {
				i, err := v.Inode(h)
				ok = err == nil && i.Mtime == at
				return nil
			}))
			return
		})
	}
}

// Copying tools look at a folder's time at the end, and set it only if it is
// wrong. So one with files that aren't saved yet must never seem to have the time
// that was set before them, however many folders there are and whenever it is.
func TestHoldFolderTimeManyFolders(t *testing.T) {
	r := newRules(t)
	r.a.Close()
	r.a = r.c.holder("many", 100_000)
	r.fill(r.mkdir(r.a.Client, "d"), "w")
	start := time.Now().UnixNano()
	past, future := int64(1000), start+int64(time.Hour)
	for name, at := range map[string]int64{"past": past, "future": future} {
		d := r.mkdir(r.a.Client, name)
		if r.a.SetSoon(d, &meta.Attrs{Mtime: &at}) == nil {
			t.Fatal("not taken")
		}
		r.must(r.a.SettleDir(t.Context(), d)) // the masters have that time
		if !r.draft(d, "f") {
			t.Fatal("no draft")
		}
		if name == "past" {
			// The client tidies up what it keeps of folders every now and then.
			var wg sync.WaitGroup
			var usual atomic.Int64
			for w := range 32 {
				wg.Go(func() {
					for n := w; n < 10_100; n += 32 {
						i, err := r.a.Make(t.Context(), &meta.Make{Parent: r.root, Name: fmt.Sprint("m", n), Kind: meta.Dir, Mode: 0755})
						if err != nil {
							t.Error(err)
							return
						}
						for try := 0; !r.draft(i.Ino, "f"); try++ {
							if try == 100 { // as a mount does when the hold is lost, on a busy machine
								if _, err := r.a.Make(t.Context(), &meta.Make{Parent: i.Ino, Name: "f", Kind: meta.File, Mode: 0644}); err != nil || usual.Add(1) > 500 {
									t.Error("no draft: ", err)
									return
								}
								break
							}
							time.Sleep(10 * time.Millisecond)
						}
					}
				})
			}
			wg.Wait()
			time.Sleep(1500 * time.Millisecond)
		}
		if i, err := r.a.Inode(t.Context(), d); err != nil || i.Mtime < start || i.Mtime > time.Now().UnixNano() {
			t.Errorf("%s: a file was made, and that isn't the folder's time: %+v %v", name, i, err)
		}
		if r.a.SetSoon(d, &meta.Attrs{Mtime: &at}) == nil {
			t.Fatal("not taken")
		}
		r.must(r.a.saveAll(t.Context()))
		r.dirIs(r.s3, d, 0755, at)
	}
}

// In a folder too long to be listed at once, names that were looked up and not
// found can be given to drafts, and no others.
func TestHoldLongFolder(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.s3, "d")
	slots := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for n := range 2100 {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if _, err := r.s3.Make(t.Context(), &meta.Make{Parent: d, Name: fmt.Sprint("old", n), Kind: meta.File}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for n := range holdAfter {
		_, err := r.a.Make(t.Context(), &meta.Make{Parent: d, Name: fmt.Sprint("x", n), Kind: meta.File})
		r.must(err)
	}
	eventually(t, "a draft", func() bool {
		r.a.Lookup(t.Context(), d, "new")
		return r.draft(d, "new")
	})
	if r.draft(d, "old2099") || r.draft(d, "unknown") {
		t.Error("a draft with a name that isn't known to be free")
	}
	r.seen(r.s3, d, "new")
}

// A large new file is seen by others only once all of it is there.
func TestHoldLargeFile(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.a.Client, "d")
	r.fill(d, "w")
	r.must(r.a.saveAll(t.Context()))
	r.a.Lookup(t.Context(), d, "large")
	if !r.draft(d, "large") {
		t.Fatal("no draft")
	}
	want := make([]byte, 40*4096+5)
	for n := range want {
		want[n] = byte(n % 251)
	}
	for ino, f := range r.a.files {
		if r.a.IsDraft(ino) {
			f.data = want
		}
	}
	var slow atomic.Bool
	r.hook(func(what string) error {
		if what == "command:patch" && slow.CompareAndSwap(false, true) {
			time.Sleep(300 * time.Millisecond)
		}
		return nil
	})
	done := make(chan error)
	go func() { done <- r.a.saveAll(r.Context()) }()
	for !slow.Load() {
		time.Sleep(time.Millisecond)
	}
	for _, c := range []*client.Client{r.s3, r.rem} {
		i, err := c.Lookup(t.Context(), d, "large")
		r.must(err)
		got := make([]byte, len(want)+10)
		n, _, _ := c.ReadAt(t.Context(), i.Ino, got, 0)
		if i.Size != uint64(len(want)) || !bytes.Equal(got[:n], want) {
			t.Errorf("seen with %d and %d bytes of %d", i.Size, n, len(want))
		}
	}
	r.must(<-done)
}

// A draft that may have been saved, as no answer came, isn't renamed or dropped
// as if it hadn't, and what is written later isn't left out.
func TestHoldNoAnswer(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.a.Client, "d")
	r.fill(d, "w")
	r.must(r.a.saveAll(t.Context()))
	for n, made := range []bool{true, false} {
		name := fmt.Sprint("x", n)
		d := r.mkdir(r.a.Client, name)
		r.a.Lookup(t.Context(), d, name)
		r.a.Lookup(t.Context(), d, name+"new")
		if !r.draft(d, name) {
			t.Fatal("no draft")
		}
		var ino uint64
		for i := range r.a.files {
			if r.a.IsDraft(i) {
				ino = i
			}
		}
		r.hook(func(what string) error {
			if made && what == "after:command:make" || !made && what == "command:make" {
				return errors.New("lost")
			}
			return nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		if err := r.a.saveAll(ctx); err == nil {
			t.Fatal("saved without an answer")
		}
		cancel()
		r.on.Store(nil)
		if !r.a.IsDraft(ino) {
			t.Fatal("not known to be saved, and forgotten")
		}
		if r.a.DropDraft(ino) || r.a.RenameDraft(ino, d, name+"new") {
			t.Error("taken for one that was never saved")
		}
		r.a.files[ino].data = []byte("more than there was at first")
		r.must(r.a.rename(t.Context(), ino, d, name, name+"new"))
		if got, err := contentOf(t.Context(), r.s3, d, name+"new"); err != nil || got != "more than there was at first" {
			t.Errorf("%q: %v", got, err)
		}
		if _, err := r.s3.Lookup(t.Context(), d, name); meta.CodeOf(err) != meta.NoEntry {
			t.Error("the old name is there:", err)
		}
	}
}

// A save that is on its way when another master takes over isn't kept waiting
// there for the folder this very client holds.
func TestHoldNewMasterWhileSaving(t *testing.T) {
	for _, late := range []bool{false, true} { // the attempt comes there before the client is known, or after
		t.Run(fmt.Sprint("late ", late), func(t *testing.T) {
			r := newRules(t)
			d := r.mkdir(r.a.Client, "d")
			r.fill(d, "w")
			r.must(r.a.saveAll(t.Context()))
			for n := range 20 {
				if !r.draft(d, fmt.Sprint("x", n)) {
					t.Fatal("no draft")
				}
			}
			was := r.c.hub.Load()
			begun := make(chan struct{})
			var once sync.Once
			r.hook(func(what string) error {
				if what != "command:make" || r.c.hub.Load() != was && !late {
					return nil
				}
				once.Do(func() { close(begun) })
				for r.c.hub.Load() == was {
					time.Sleep(time.Millisecond)
				}
				if late {
					r.on.Store(nil)
					time.Sleep(3 * time.Second / 2)
				}
				return errors.New("the master died")
			})
			done := make(chan error, 1)
			go func() { done <- r.a.saveAll(t.Context()) }()
			<-begun
			r.c.NewMaster()
			from := time.Now()
			if err := <-done; err != nil {
				t.Error("not saved:", err)
			}
			if d := time.Since(from); d > 3*time.Second {
				t.Errorf("saving took %v after the new master was there", d)
			}
			r.hook(func(string) error { return nil })
			for n := range 20 {
				r.seen(r.s3, d, fmt.Sprint("x", n))
			}
		})
	}
}

// A request to hold a folder that was granted by a master that then died isn't
// granted by the next one when it is repeated: it is no new entry of the log, so
// who learned meanwhile what is in the folder wouldn't forget it.
func TestHoldNotByRepeating(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.s3, "d")
	was := r.c.term.Load()
	begun, learned := make(chan struct{}), make(chan struct{})
	var step atomic.Int32
	r.hook(func(what string) error {
		switch {
		case what == "after:command:hold" && step.CompareAndSwap(0, 1):
			close(begun)
			for r.c.term.Load() == was {
				time.Sleep(time.Millisecond)
			}
			return errors.New("the master died")
		case what == "command:hold" && step.CompareAndSwap(1, 2):
			<-learned
		}
		return nil
	})
	// Those made before the client has heard from the master don't count.
	n := 0
	eventually(t, "that the folder is asked for", func() bool {
		_, err := r.a.Make(t.Context(), &meta.Make{Parent: d, Name: fmt.Sprint("m", n), Kind: meta.File, Mode: 0644})
		r.must(err)
		n++
		select {
		case <-begun:
			return true
		default:
			return false
		}
	})
	r.c.NewMaster()
	eventually(t, "that it knows the folder", func() bool {
		r.rem.Inode(t.Context(), d)
		r.list(r.rem, d)
		return r.rem.Remembered(d) != nil
	})
	r.list(r.rem, d)
	r.a.Inode(t.Context(), d) // is a watcher at the new master
	time.Sleep(300 * time.Millisecond)
	close(learned)
	for range 30 {
		r.a.Lookup(t.Context(), d, "new")
		if r.draft(d, "new") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.a.mu.Lock()
	made := len(r.a.files) > 0
	r.a.mu.Unlock()
	if made {
		r.seen(r.rem, d, "new")
	}
}
