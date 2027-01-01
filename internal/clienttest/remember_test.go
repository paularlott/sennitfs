package clienttest

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// remembering has memory for about n files and names.
func (c *Cluster) remembering(name string, n int) *client.Client {
	return client.New(client.Config{Cluster: c, Gateway: name, Kind: "test", Patience: 10 * time.Second, Remember: int64(n) * 250})
}

// slot is one name, or one file's attributes. past are its values so far, each
// with the time when the change that ended it was known to be made.
type slot struct {
	change1 sync.Mutex // one at a time

	mu       sync.Mutex
	changing bool
	value    atomic.Uint64
	past     []past
}

type past struct {
	value uint64
	until time.Duration
}

// late is how old what a client gives out can be: a change is heard of a moment
// later, and by one that is cut off not before its lease is over.
const late = watch.Lease + 300*time.Millisecond

// change runs one change with no other of the same slot.
func (s *slot) change(fn func() uint64) {
	s.change1.Lock()
	defer s.change1.Unlock()
	s.mu.Lock()
	s.changing = true
	s.mu.Unlock()
	v := fn()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.past = append(s.past, past{s.value.Load(), watch.Now()})
	s.value.Store(v)
	s.changing = false
}

// see runs a read and checks that what it gives was so not long before. now says
// that it has to be as it is.
func (s *slot) see(t *testing.T, what string, now bool, fn func() uint64) bool {
	s.mu.Lock()
	sure := !s.changing
	begun, n := watch.Now(), len(s.past)
	s.mu.Unlock()
	got := fn()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !sure || s.changing || len(s.past) != n {
		return false
	}
	if got == s.value.Load() {
		return true
	}
	if !now {
		for _, p := range s.past {
			if p.value == got && p.until > begun-late {
				return true
			}
		}
	}
	t.Errorf("%s: %d, and it is %d", what, got, s.value.Load())
	return true
}

// Clients that remember give out nothing that was changed long before, whoever
// changed it, while leases lapse, answers are lost, and masters change. Once
// nothing changes any more all is as it is.
func TestRemembering(t *testing.T) {
	for _, max := range []int{100_000, 40} { // with room for all, and for little
		t.Run(fmt.Sprint(max), func(t *testing.T) {
			t.Parallel()
			testRemembering(t, max)
		})
	}
}

func testRemembering(t *testing.T, max int) {
	c, err := New(t.TempDir(), 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var asked, quiet atomic.Int64
	c.Fail = func(what string) error {
		switch {
		case what == "watch":
			if quiet.Load() > int64(watch.Now()) || rand.IntN(50) == 0 {
				return errors.New("no answer")
			}
		case what == "query:lookup" || what == "query:inode" || what == "query:pieces" || what == "query:readdir":
			asked.Add(1)
			fallthrough
		default:
			if n := rand.IntN(400); n == 0 {
				return errors.New("lost")
			} else if n < 20 {
				time.Sleep(time.Duration(rand.IntN(3000)) * time.Microsecond)
			}
		}
		return nil
	}
	ctx := t.Context()
	var cl []*client.Client
	for n := range 3 {
		cl = append(cl, c.remembering(fmt.Sprint("g", n), max))
		defer cl[n].Close()
	}
	b, err := cl[0].CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	var dirs [3]uint64
	for n := range dirs {
		i, err := cl[n].Make(ctx, &meta.Make{Parent: b.Root, Name: fmt.Sprint("d", n), Kind: meta.Dir, Mode: 0755})
		if err != nil {
			t.Fatal(err)
		}
		dirs[n] = i.Ino
	}
	const names = 12
	var entries [3][names]slot
	var modes, sizes [4]slot
	var files [4]uint64
	for n := range files {
		i, err := cl[0].Make(ctx, &meta.Make{Parent: b.Root, Name: fmt.Sprint("f", n), Kind: meta.File, Mode: 0})
		if err != nil {
			t.Fatal(err)
		}
		files[n] = i.Ino
	}
	fatal := func(what string, err error) { t.Errorf("%s: %v", what, err) }
	var reads, checked atomic.Int64
	// look has one client look at one thing in one of several ways.
	look := func(x *client.Client, what, d, n, f int, now bool) int64 {
		ok, e, name := false, &entries[d][n], fmt.Sprint("n", n)
		switch what {
		case 0, 1, 2:
			ok = e.see(t, "lookup "+name, now, func() uint64 {
				i, err := x.Lookup(ctx, dirs[d], name)
				if meta.CodeOf(err) == meta.NoEntry {
					return 0
				} else if err != nil {
					fatal("lookup", err)
					return 0
				}
				return i.Ino
			})
		case 3:
			ok = e.see(t, "list for "+name, now, func() uint64 {
				p, err := x.ReadDir(ctx, dirs[d], "", 1000)
				if err != nil {
					fatal("readdir", err)
					return 0
				}
				for _, i := range p.List {
					if i.Name == name {
						return i.Ino
					}
				}
				return 0
			})
		case 4, 5:
			ok = modes[f].see(t, "mode", now, func() uint64 {
				i, err := x.Inode(ctx, files[f])
				if err != nil {
					fatal("inode", err)
					return 0
				}
				return uint64(i.Mode)
			})
		case 6:
			ok = sizes[f].see(t, "content", now, func() uint64 {
				p := make([]byte, 16)
				n, _, err := x.ReadAt(ctx, files[f], p, 0)
				if n == 0 {
					return 0
				}
				var v uint64
				fmt.Sscanf(string(p[:n]), "%d", &v)
				_ = err
				return v
			})
		}
		if ok {
			return 1
		}
		return 0
	}
	stop := time.Now().Add(6 * time.Second)
	var wg sync.WaitGroup
	wg.Go(func() { // leases that lapse, and another master
		for time.Now().Before(stop) {
			time.Sleep(time.Duration(rand.IntN(1200)) * time.Millisecond)
			if rand.IntN(2) == 0 {
				quiet.Store(int64(watch.Now() + time.Duration(rand.IntN(1500))*time.Millisecond))
			} else {
				if rand.IntN(2) == 0 { // cut off from the new one meanwhile
					quiet.Store(int64(watch.Now() + watch.Over + 500*time.Millisecond))
				}
				c.NewMaster()
			}
		}
	})
	for w := range 12 {
		x := cl[w%3]
		writer := w < 5
		wg.Go(func() {
			for time.Now().Before(stop) && !t.Failed() {
				d, n := rand.IntN(3), rand.IntN(names)
				name := fmt.Sprint("n", n)
				e := &entries[d][n]
				f := rand.IntN(4)
				if writer {
					time.Sleep(time.Duration(rand.IntN(4000)) * time.Microsecond)
					switch rand.IntN(5) {
					case 0, 1:
						e.change(func() uint64 {
							was := e.value.Load()
							if was != 0 && rand.IntN(2) == 0 {
								if err := x.Remove(ctx, dirs[d], name, false); err != nil {
									fatal("remove", err)
								}
								return 0
							} else if was != 0 { // replaced, as rsync does
								i, err := x.Make(ctx, &meta.Make{Parent: dirs[d], Name: name + ".tmp", Kind: meta.File, Mode: 0644, Verf: fmt.Sprint(rand.Uint64())})
								if err != nil {
									fatal("make", err)
									return was
								}
								if _, err := x.Rename(ctx, &meta.Rename{FromParent: dirs[d], FromName: name + ".tmp", ToParent: dirs[d], ToName: name}); err != nil {
									fatal("rename", err)
								}
								return i.Ino
							}
							i, err := x.Make(ctx, &meta.Make{Parent: dirs[d], Name: name, Kind: meta.File, Mode: 0644, Verf: fmt.Sprint(rand.Uint64())})
							if err != nil {
								fatal("make", err)
								return 0
							}
							return i.Ino
						})
					case 2, 3:
						modes[f].change(func() uint64 {
							m := rand.Uint32N(07777)
							if _, err := x.SetAttr(ctx, &meta.SetAttr{Ino: files[f], Attrs: meta.Attrs{Mode: &m}}); err != nil {
								fatal("setattr", err)
							}
							return uint64(m)
						})
					case 4:
						sizes[f].change(func() uint64 {
							v := sizes[f].value.Load() + 1
							data := []byte(fmt.Sprintf("%016d", v))
							if _, err := x.WriteAt(ctx, files[f], []client.Span{{Off: 0, Data: data}}, 0); err != nil {
								fatal("write", err)
							}
							return v
						})
					}
					continue
				}
				checked.Add(look(x, rand.IntN(7), d, n, f, false))
				reads.Add(1)
				if rand.IntN(3) == 0 {
					time.Sleep(time.Duration(rand.IntN(300)) * time.Microsecond)
				}
			}
		})
	}
	wg.Wait()
	quiet.Store(0)
	time.Sleep(late)
	for _, x := range cl {
		for d := range dirs {
			for n := range names {
				look(x, 0, d, n, 0, true)
				look(x, 3, d, n, 0, true)
			}
		}
		for f := range files {
			look(x, 4, 0, 0, f, true)
			look(x, 6, 0, 0, f, true)
		}
	}
	t.Logf("%d reads, %d of them checked, %d requests for them", reads.Load(), checked.Load(), asked.Load())
	if max > 1000 && (checked.Load() < reads.Load()/3 || asked.Load() > reads.Load()) {
		t.Error("too little was remembered or checked for this to say much")
	}
	if p := c.Check(); len(p) > 0 {
		t.Error(p)
	}
}

// No change waits for a client, living or cut off. One that is cut off goes by
// what it remembers no longer than its lease, and then doesn't know anything.
func TestRememberingLeaves(t *testing.T) {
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
	a, b := c.remembering("a", 1000), c.Client("b")
	defer b.Close()
	ctx := context.Background()
	k, err := a.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 1})
	if err != nil {
		t.Fatal(err)
	}
	set := func(m uint32) time.Duration {
		begun := time.Now()
		if _, err := b.SetAttr(ctx, &meta.SetAttr{Ino: k.Root, Attrs: meta.Attrs{Mode: &m}}); err != nil {
			t.Fatal(err)
		}
		return time.Since(begun)
	}
	look := func(want uint32) {
		if i, err := a.Inode(ctx, k.Root); err != nil || i.Mode != want {
			t.Fatal(i, err)
		}
	}
	look(k.DirMode)
	time.Sleep(50 * time.Millisecond)
	for m := range uint32(20) {
		if d := set(m); d > 100*time.Millisecond {
			t.Error("waited for a living client", d)
		}
		eventually(t, "the change", func() bool { i, err := a.Inode(ctx, k.Root); return err == nil && i.Mode == m })
	}
	cut.Store(true)
	time.Sleep(300 * time.Millisecond)
	if d := set(0700); d > 100*time.Millisecond {
		t.Error("waited for a client that is cut off", d)
	}
	time.Sleep(watch.Lease)
	look(0700)
	set(0701)
	cut.Store(false)
	look(0701)
	time.Sleep(600 * time.Millisecond)
	look(0701)
	a.Close()
	time.Sleep(50 * time.Millisecond)
	if d := set(0702); d > 100*time.Millisecond {
		t.Error("waited for one that left", d)
	}
}

// A client that is cut off while another master takes over goes on with what it
// remembers until its lease is over. The new master changes nothing before.
func TestRememberingNewMaster(t *testing.T) {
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
	a, b := c.remembering("a", 1000), c.Client("b")
	defer a.Close()
	defer b.Close()
	ctx := t.Context()
	k, err := a.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 1})
	if err != nil {
		t.Fatal(err)
	}
	a.Inode(ctx, k.Root)
	time.Sleep(300 * time.Millisecond)
	a.Inode(ctx, k.Root)
	cut.Store(true)
	var done atomic.Bool
	go func() {
		c.NewMaster()
		m := uint32(0123)
		if _, err := b.SetAttr(ctx, &meta.SetAttr{Ino: k.Root, Attrs: meta.Attrs{Mode: &m}}); err != nil {
			t.Error(err)
		}
		done.Store(true)
	}()
	for old := 0; ; old++ {
		after := done.Load()
		i, err := a.Inode(ctx, k.Root)
		if err != nil {
			t.Fatal(err)
		}
		if after && i.Mode != 0123 {
			t.Fatal("given out after it was changed")
		}
		if after {
			if old < 100 {
				t.Error("it hardly remembered anything:", old)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// A name that another made or removed in a folder that is known as a whole is
// asked for again, and no other name is.
func TestRememberingOneName(t *testing.T) {
	r := newRules(t)
	d := r.mkdir(r.rem, "d")
	i, err := r.rem.Make(t.Context(), &meta.Make{Parent: d, Name: "old", Kind: meta.File})
	r.must(err)
	if _, err := r.rem.ReadDir(t.Context(), d, "", 1000); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	r.hook(func(what string) error {
		if what == "query:lookup" {
			asked.Add(1)
		}
		return nil
	})
	is := func(name string, want uint64, asks int32) {
		t.Helper()
		asked.Store(0)
		i, err := r.rem.Lookup(t.Context(), d, name)
		if want == 0 && meta.CodeOf(err) != meta.NoEntry || want != 0 && (err != nil || i.Ino != want) {
			t.Errorf("%s is %v, %v", name, i, err)
		}
		if n := asked.Load(); n != asks {
			t.Errorf("%s was asked for %d times, not %d", name, n, asks)
		}
	}
	for n := 0; n < 200; n++ { // until it has a lease, and the folder is known
		asked.Store(0)
		r.rem.ReadDir(t.Context(), d, "", 1000)
		if r.rem.Lookup(t.Context(), d, "none"); asked.Load() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	is("none", 0, 0)
	is("new", 0, 0)
	n, err := r.s3.Make(t.Context(), &meta.Make{Parent: d, Name: "new", Kind: meta.File})
	r.must(err)
	r.c.Heard()
	is("none", 0, 0)
	is("new", n.Ino, 1)
	is("old", i.Ino, 0)
	r.must(r.s3.Remove(t.Context(), d, "old", false))
	r.c.Heard()
	is("old", 0, 1)
	is("old", 0, 0)
	is("none", 0, 0)
}

// Folders that are known are listed from memory, in the master's order and with
// its pages, and what others change in them is seen.
func TestRememberingList(t *testing.T) {
	r := newRules(t)
	var dirs []uint64
	for d := range 60 {
		dir := r.mkdir(r.s3, fmt.Sprint("d", d))
		dirs = append(dirs, dir)
		for n := range 7 { // "a-" is before the folder "a/", and that before "a0"
			kind := meta.File
			if n%3 == 0 {
				kind = meta.Dir
			}
			_, err := r.s3.Make(t.Context(), &meta.Make{Parent: dir, Name: []string{"a", "a-", "a0", "b", "B", "c.php", "é"}[n], Kind: kind, Mode: 0755})
			r.must(err)
		}
	}
	var lists, lookups atomic.Int32
	r.hook(func(what string) error {
		switch what {
		case "query:readdir":
			lists.Add(1)
		case "query:lookup":
			lookups.Add(1)
		}
		return nil
	})
	same := func(dir uint64, page int) {
		t.Helper()
		after := ""
		for {
			got, err := r.rem.ReadDir(t.Context(), dir, after, page)
			r.must(err)
			want, err := r.s3.ReadDir(t.Context(), dir, after, page)
			r.must(err)
			if got.More != want.More || len(got.List) != len(want.List) {
				t.Fatalf("%d and %v, not %d and %v", len(got.List), got.More, len(want.List), want.More)
			}
			for n, i := range want.List {
				if got.List[n].Name != i.Name || got.List[n].Version != i.Version {
					t.Fatalf("%s, not %s", got.List[n].Name, i.Name)
				}
				after = i.EntryKey()
			}
			if !want.More {
				return
			}
		}
	}
	eventually(t, "that it remembers", func() bool {
		r.rem.Inode(t.Context(), r.root)
		r.list(r.rem, r.root)
		return r.rem.Remembered(r.root) != nil
	})
	for _, d := range dirs[:30] {
		r.list(r.rem, d)
	}
	for n := int32(-1); n != lists.Load(); { // the folders in them are listed ahead
		n = lists.Load()
		time.Sleep(200 * time.Millisecond)
	}
	lists.Store(0)
	for _, d := range dirs[:30] {
		r.list(r.rem, d)
	}
	if n := lists.Load(); n != 0 {
		t.Errorf("%d questions to list what is known", n)
	}
	for _, d := range dirs[:30] {
		same(d, 1000)
		same(d, 3)
	}
	r.must(r.s3.Remove(t.Context(), dirs[0], "b", true))
	_, err := r.s3.Make(t.Context(), &meta.Make{Parent: dirs[1], Name: "new", Kind: meta.File})
	r.must(err)
	r.c.Heard()
	same(dirs[0], 1000)
	same(dirs[1], 1000)

	// Names looked up one after another, in folders nobody listed.
	x := r.c.remembering("x", 1000)
	defer x.Close()
	eventually(t, "that it remembers", func() bool {
		x.Inode(t.Context(), r.root)
		r.list(x, r.root)
		return x.Remembered(r.root) != nil
	})
	lookups.Store(0)
	for _, d := range dirs[30:] {
		for _, name := range []string{"a", "a-", "a0", "c.php", "é"} {
			_, err := x.Lookup(t.Context(), d, name)
			r.must(err)
		}
		if _, err := x.Lookup(t.Context(), d, "none"); meta.CodeOf(err) != meta.NoEntry {
			t.Error("found what isn't there:", err)
		}
	}
	if n := lookups.Load(); n > 12 {
		t.Errorf("%d single questions for 180 names in 30 folders", n)
	}
}
