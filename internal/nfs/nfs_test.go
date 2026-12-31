package nfs

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

func random(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

func TestHandlesOnBothServers(t *testing.T) {
	x := setup(t)
	a, b := dial(t, x.s[0], 7, 8), dial(t, x.s[1], 7, 8)
	root := a.mount("/files")
	d, _, st := a.mkdir(root, "dir", 02750)
	must(t, st, ok, "mkdir")
	h, at, st := a.create(d, "f", 04751)
	must(t, st, ok, "create")
	if at.UID != 7 || at.GID != 8 || at.Mode != 04751 || at.Type != 1 {
		t.Fatalf("new file: %+v", at)
	}
	if da, _ := b.attr(d); da == nil || da.Mode != 02750 || da.UID != 7 {
		t.Fatalf("new folder: %+v", da)
	}
	_, st = a.write(h, 0, []byte("hello"), 2)
	must(t, st, ok, "write")
	if g, _ := b.lookup(b.mount("/files/dir"), "f"); !bytes.Equal(g, h) {
		t.Fatalf("handles differ: %x and %x", g, h)
	}
	// Moved with its folder, the file keeps its handle.
	st, _ = b.v3(14, root, "dir", root, "moved")
	must(t, st, ok, "rename")
	st, _ = b.v3(14, d, "f", root, "g")
	must(t, st, ok, "rename")
	if got := b.all(h); string(got) != "hello" {
		t.Fatalf("read %q", got)
	}
	if up, _ := b.lookup(d, ".."); !bytes.Equal(up, root) {
		t.Fatalf(".. is %x, want %x", up, root)
	}
	top := a.mount("/")
	if up, _ := a.lookup(root, ".."); !bytes.Equal(up, top) {
		t.Fatalf(".. of a bucket is %x, want %x", up, top)
	}
	// Removed on one, it is gone on the other.
	st, _ = a.v3(12, root, "g")
	must(t, st, ok, "remove")
	_, st = b.attr(h)
	must(t, st, stale, "attributes of a removed file")
	_, _, _, st = b.read(h, 0, 10)
	must(t, st, stale, "reading a removed file")
	_, st = b.write(h, 0, []byte("x"), 0)
	must(t, st, stale, "writing a removed file")
}

func TestErrors(t *testing.T) {
	x := setup(t)
	if _, err := x.c[0].CreateBucket(t.Context(), &meta.CreateBucket{Name: "other", Copies: 1}); err != nil {
		t.Fatal(err)
	}
	a := dial(t, x.s[0], 0, 0)
	top, root, other := a.mount("/"), a.mount("/files/"), a.mount("other")
	d, _, _ := a.mkdir(root, "d", 0755)
	f, _, _ := a.create(d, "f", 0644)
	do := func(want uint32, what string, proc uint32, args ...any) {
		t.Helper()
		st, _ := a.v3(proc, args...)
		must(t, st, want, what)
	}
	do(noent, "lookup", 3, root, "none")
	do(63, "long name", 3, root, strings.Repeat("x", 256))
	do(notdir, "lookup in a file", 3, f, "none")
	do(xdev, "rename across buckets", 14, d, "f", other, "f")
	do(notempty, "rmdir", 13, root, "d")
	do(isdir, "remove a folder", 12, root, "d")
	do(notdir, "rmdir a file", 13, d, "f")
	do(22, "a folder into itself", 14, root, "d", d, "e")
	do(exist, "mkdir over a file", 9, d, "f", sattr(0755))
	do(exist, "create over a folder", 8, root, "d", uint32(0), sattr(0644))
	do(acces, "making a bucket", 9, top, "new", sattr(0755))
	do(exist, "making one that exists", 9, top, "files", sattr(0755))
	do(acces, "removing a bucket", 13, top, "other")
	do(acces, "renaming a bucket", 14, top, "other", top, "new")
	do(10001, "a bad handle", 1, []byte("nonsense"))
	do(isdir, "reading a folder", 6, d, uint64(0), uint32(10))
	do(27, "too large", 7, f, uint64(1)<<60, uint32(1), uint32(0), []byte("x"))
	do(xdev, "a hard link in another bucket", 15, f, other, "l")
	do(10002, "a guard", 2, f, sattr(0600), true, [2]uint32{1, 2})
	r, err := a.call(100005, 3, 1, enc("/none"))
	var st uint32
	if err != nil {
		t.Fatal(err)
	}
	a.get(r, &st)
	must(t, st, noent, "mounting what isn't there")
}

func TestAttributes(t *testing.T) {
	x := setup(t)
	a, b := dial(t, x.s[0], 5, 6), dial(t, x.s[1], 0, 0)
	root := a.mount("/files")
	h, _, _ := a.create(root, "f", 0640)
	// chown, chmod, size and time on one, seen on the other.
	st, _ := b.v3(2, h, raw(enc(true, uint32(01604), true, uint32(55), true, uint32(66), true, uint64(10000), uint32(0), uint32(2), uint32(1234567), uint32(89))), false)
	must(t, st, ok, "setattr")
	at, _ := b.attr(h)
	if at.Mode != 01604 || at.UID != 55 || at.GID != 66 || at.Size != 10000 || at.Mtime != [2]uint32{1234567, 89} {
		t.Fatalf("%+v", at)
	}
	if at.Ctime[0] < uint32(time.Now().Unix()-60) {
		t.Fatalf("ctime %v", at.Ctime)
	}
	st, _ = b.v3(2, h, raw(enc(false, true, uint32(5), false, false, uint32(0), uint32(0))), false)
	must(t, st, ok, "chown")
	// A time set after unsaved writes stays.
	a.write(h, 0, []byte("x"), 0)
	if at, _ := a.attr(h); at.Mtime[0] == 1234567 {
		t.Fatal("an unsaved write doesn't show in the time")
	}
	st, _ = a.v3(2, h, raw(enc(false, false, false, false, uint32(0), uint32(2), uint32(99), uint32(0))), false)
	must(t, st, ok, "utimes")
	if _, st := a.commit(h); st != 0 {
		t.Fatal(st)
	}
	if at, _ := b.attr(h); at.Mtime[0] != 99 {
		t.Fatalf("mtime %v", at.Mtime)
	}

	// ACCESS, for owner, group by the list, others and root.
	h, _, _ = a.create(root, "g", 0750) // of 5:6
	for _, c := range []struct {
		uid, gid uint32
		gids     []uint32
		want     uint32
	}{{5, 1, nil, 1 | 4 | 8 | 32}, {1, 1, []uint32{3, 6}, 1 | 32}, {1, 1, nil, 0}, {0, 0, nil, 1 | 4 | 8 | 32}} {
		w := dial(t, x.s[1], c.uid, c.gid, c.gids...)
		st, r := w.v3(4, h, uint32(63))
		must(t, st, ok, "access")
		w.post(r)
		var got uint32
		if w.get(r, &got); got != c.want {
			t.Errorf("access for %d:%d %v is %#x, want %#x", c.uid, c.gid, c.gids, got, c.want)
		}
	}

	// Links.
	l, at, st := a.made(a.v3(10, root, "l", sattr(0777), "../some/where"))
	must(t, st, ok, "symlink")
	if at.Type != 5 || at.UID != 5 {
		t.Fatalf("%+v", at)
	}
	st, r := b.v3(5, l)
	must(t, st, ok, "readlink")
	b.post(r)
	var target string
	if b.get(r, &target); target != "../some/where" {
		t.Fatalf("target %q", target)
	}
	st, r = b.v3(18, root)
	must(t, st, ok, "fsstat")
	b.post(r)
	var total uint64
	if b.get(r, &total); total != 3*500e9/2 {
		t.Fatalf("total %d", total)
	}
}

func TestUnsavedData(t *testing.T) {
	x := setup(t)
	a, b := dial(t, x.s[0], 1, 1), dial(t, x.s[1], 1, 1)
	root := a.mount("/files")
	h, _, _ := a.create(root, "f", 0644)
	before, _ := a.attr(h)
	_, st := a.write(h, 5000, []byte("abc"), 0)
	must(t, st, ok, "write")
	at, _ := a.attr(h)
	if at.Size != 5003 || at.Mtime == before.Mtime {
		t.Fatalf("own unsaved write doesn't show: %+v", at)
	}
	if at, _ := b.attr(h); at.Size != 0 {
		t.Fatalf("the other shows %d bytes", at.Size)
	}
	_, st = a.commit(h)
	must(t, st, ok, "commit")
	if at, _ := b.attr(h); at.Size != 5003 {
		t.Fatalf("after COMMIT the other shows %d bytes", at.Size)
	}
	// Reading saves first, and later writes win.
	a.write(h, 0, []byte("111111"), 0)
	a.write(h, 2, []byte("22"), 0)
	if got, _, at, _ := a.read(h, 0, 6); string(got) != "112211" || at.Size != 5003 {
		t.Fatalf("read %q of %d", got, at.Size)
	}
	// Truncated after an unsaved write, it stays short.
	a.write(h, 9000, []byte("tail"), 0)
	st, _ = a.v3(2, h, size(3), false)
	must(t, st, ok, "truncate")
	if got := b.all(h); string(got) != "112" {
		t.Fatalf("read %q", got)
	}
	// With nobody asking, it is saved after a while.
	a.write(h, 3, []byte("later"), 0)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if got := b.all(h); string(got) == "112later" {
			break
		}
		if time.Now().After(end) {
			t.Fatal("never saved")
		}
	}
}

// TestFailedFlush: COMMIT fails while the data can't be saved, and the data is
// still there for the next.
func TestFailedFlush(t *testing.T) {
	x := setupWith(t, Options{}, 200*time.Millisecond)
	a, b := dial(t, x.s[0], 1, 1), dial(t, x.s[1], 1, 1)
	root := a.mount("/files")
	h, _, _ := a.create(root, "f", 0644)
	for _, broken := range []string{"put:", "command:patch", "after:command:patch", "query:allocate"} {
		want := random(10000)
		verf, st := a.write(h, 0, want, 0)
		must(t, st, ok, "write")
		x.failing(func(what string) error {
			// Where to put it is known, until putting it there fails.
			if strings.HasPrefix(what, broken) || broken == "query:allocate" && strings.HasPrefix(what, "put:") {
				return errTest
			}
			return nil
		})
		_, st = a.commit(h)
		must(t, st, jukebox, "commit without "+broken)
		_, st = a.write(h, 0, []byte("stable"), 2)
		must(t, st, jukebox, "a stable write without "+broken)
		_, st = a.write(h, 100, []byte("more"), 0)
		must(t, st, ok, "write")
		copy(want, "stable")
		copy(want[100:], "more")
		if at, _ := a.attr(h); at.Size != 10000 {
			t.Fatalf("size %d", at.Size)
		}
		x.failing(nil)
		v2, st := a.commit(h)
		must(t, st, ok, "commit")
		if v2 != verf {
			t.Fatal("the verifier changed though nothing was lost")
		}
		if got := b.all(h); !bytes.Equal(got, want) {
			t.Fatalf("%s: content differs", broken)
		}
	}
}

// TestClusterAway: nothing is said to be missing when the cluster can't tell.
func TestClusterAway(t *testing.T) {
	x := setupWith(t, Options{}, 100*time.Millisecond)
	a := dial(t, x.s[0], 1, 1)
	root := a.mount("/files")
	h, _, _ := a.create(root, "f", 0644)
	x.failing(func(what string) error { return &meta.Error{Code: meta.NotActive} })
	for what, c := range map[string][]any{
		"getattr": {uint32(1), h}, "lookup": {uint32(3), root, "f"}, "access": {uint32(4), h, uint32(1)}, "read": {uint32(6), h, uint64(0), uint32(5)},
		"write": {uint32(7), h, uint64(0), uint32(1), uint32(0), "x"}, "create": {uint32(8), root, "n", uint32(0), sattr(0644)},
		"mkdir": {uint32(9), root, "n", sattr(0755)}, "remove": {uint32(12), root, "f"}, "rename": {uint32(14), root, "f", root, "g"},
		"readdirplus": {uint32(17), root, uint64(0), uint64(0), uint32(4096), uint32(4096)}, "fsstat": {uint32(18), root},
	} {
		st, _ := a.v3(c[0].(uint32), c[1:]...)
		if st != jukebox {
			t.Errorf("%s: %d", what, st)
		}
	}
	// An answer that is lost: asking again would find the change made.
	x.failing(func(what string) error {
		if strings.HasPrefix(what, "after:command") {
			return errTest
		}
		return nil
	})
	for what, c := range map[string][]any{"mkdir": {uint32(9), root, "n2", sattr(0755)}, "remove": {uint32(12), root, "f"}} {
		if st, _ := a.v3(c[0].(uint32), c[1:]...); st != eio {
			t.Errorf("%s with its answer lost: %d", what, st)
		}
	}
}

func TestMemoryLimit(t *testing.T) {
	x := setupWith(t, Options{MaxDirty: 1 << 20}, 5*time.Second)
	a := dial(t, x.s[0], 1, 1)
	root := a.mount("/files")
	var wg sync.WaitGroup
	for n := range 4 {
		h, _, st := a.create(root, fmt.Sprint(n), 0644)
		must(t, st, ok, "create")
		w := dial(t, x.s[0], 1, 1)
		wg.Go(func() {
			want := random(3 << 20)
			for off := 0; off < len(want); off += 128 << 10 {
				if _, st := w.write(h, uint64(off), want[off:off+128<<10], 0); st != 0 {
					t.Errorf("write: %d", st)
				}
				x.s[0].data.mu.Lock()
				if n := x.s[0].data.total; n > 1<<20 {
					t.Errorf("%d bytes held", n)
				}
				x.s[0].data.mu.Unlock()
			}
			w.commit(h)
			if !bytes.Equal(w.all(h), want) {
				t.Error("content differs")
			}
		})
	}
	wg.Wait()
	if n := x.s[0].data.total; n != 0 {
		t.Errorf("%d bytes still counted", n)
	}
}

// TestWritesAndCommits writes one file from many connections, each its own
// bytes, over and over, with commits, reads and failures in between. The last
// that each wrote has to be there.
func TestWritesAndCommits(t *testing.T) {
	x := setupWith(t, Options{}, 300*time.Millisecond)
	first := dial(t, x.s[0], 1, 1)
	h, _, _ := first.create(first.mount("/files"), "f", 0644)
	const parts, each = 8, 1000 // not aligned with chunks
	var last [parts][]byte
	var wg sync.WaitGroup
	var count atomic.Int32
	x.failing(func(what string) error {
		if (what == "command:patch" || what == "after:command:patch" || what == "put:s1") && count.Add(1)%7 == 0 {
			return errTest
		}
		return nil
	})
	for n := range parts {
		w := dial(t, x.s[n%2], 1, 1) // half through each server
		wg.Go(func() {
			for k := range 60 {
				b := random(each)
				off, l := 0, each
				if k > 0 && k%3 == 0 { // a part of it
					off = rand.IntN(each)
					l = rand.IntN(each-off) + 1
					copy(b[:off], last[n])
					copy(b[off+l:], last[n][off+l:])
				}
				if _, st := w.write(h, uint64(n*each+off), b[off:off+l], 0); st != 0 {
					t.Errorf("write: %d", st)
				}
				last[n] = b
				if k%4 == 0 {
					for {
						_, st := w.commit(h)
						if st == 0 {
							break
						}
						if st != jukebox {
							t.Errorf("commit: %d", st)
							return
						}
					}
				}
				if k%5 == 0 {
					if got, _, _, st := w.read(h, uint64(n*each), each); st == 0 && !bytes.Equal(got, b) {
						t.Errorf("part %d: own write isn't read back", n)
					}
				}
			}
		})
	}
	wg.Wait()
	x.failing(nil)
	for n := range x.s {
		_, st := dial(t, x.s[n], 1, 1).commit(h)
		must(t, st, ok, "commit")
	}
	if got := first.all(h); !bytes.Equal(got, bytes.Join(last[:], nil)) {
		t.Fatal("content differs")
	}
}

func TestExclusiveCreate(t *testing.T) {
	x := setup(t)
	a := dial(t, x.s[0], 1, 2)
	root := a.mount("/files")
	h, _, st := a.exclusive(root, "f", 42)
	must(t, st, ok, "create")
	for n := range x.s { // sent again, to either
		g, at, st := dial(t, x.s[n], 1, 2).exclusive(root, "f", 42)
		must(t, st, ok, "the same again")
		if !bytes.Equal(g, h) || at.UID != 1 || at.GID != 2 {
			t.Fatalf("another file: %+v", at)
		}
	}
	_, _, st = a.exclusive(root, "f", 43)
	must(t, st, exist, "another verifier")
	st, _ = a.v3(2, h, sattr(0600), false)
	must(t, st, ok, "setattr")

	// Many at once, on both servers and in both versions: one wins each name.
	const names, each = 15, 8
	wins := make([]atomic.Int32, names)
	var wg sync.WaitGroup
	for k := range each {
		w := dial(t, x.s[k%2], uint32(k+10), 1)
		w.register(fmt.Sprint("c", k))
		wg.Go(func() {
			for n := range names {
				name := fmt.Sprint("race", n)
				var st uint32
				switch k / 2 {
				case 0:
					_, _, st = w.exclusive(root, name, uint64(k))
				case 1:
					_, st = w.open4(root, name, "o", exclusive4(uint64(k)))
				case 2:
					_, st = w.open4(root, name, "o", guarded4())
				case 3:
					_, _, st = w.made(w.v3(8, root, name, uint32(1), sattr(0644)))
				}
				if st == 0 {
					wins[n].Add(1)
				} else if st != exist {
					t.Errorf("status %d", st)
				}
			}
		})
	}
	wg.Wait()
	for n := range wins {
		if c := wins[n].Load(); c != 1 {
			t.Errorf("name %d was made by %d", n, c)
		}
	}
}

// TestExclusiveCreateCutShort: the file may have been made, but the answer was lost.
func TestExclusiveCreateCutShort(t *testing.T) {
	x := setupWith(t, Options{}, 100*time.Millisecond)
	a, b := dial(t, x.s[0], 1, 2), dial(t, x.s[1], 1, 2)
	root := a.mount("/files")
	for n, broken := range []string{"command:make", "after:command:make"} {
		name := fmt.Sprint(n)
		x.failing(func(what string) error {
			if what == broken {
				return errTest
			}
			return nil
		})
		_, _, st := a.exclusive(root, name, 1)
		must(t, st, jukebox, broken)
		x.failing(nil)
		if n == 1 {
			_, _, st = b.exclusive(root, name, 2)
			must(t, st, exist, "another's")
		}
		_, at, st := b.exclusive(root, name, 1)
		must(t, st, ok, "again")
		if at.UID != 1 || at.GID != 2 {
			t.Errorf("owner %d:%d", at.UID, at.GID)
		}
	}
}

func TestReadDir(t *testing.T) {
	x := setup(t)
	a := dial(t, x.s[0], 0, 0)
	root := a.mount("/files")
	d, _, _ := a.mkdir(root, "d", 0755)
	want := map[string]bool{".": true, "..": true}
	i, err := x.c[0].Lookup(t.Context(), x.bucket.Root, "d")
	if err != nil {
		t.Fatal(err)
	}
	for n := range 3000 {
		name := fmt.Sprintf("entry-%d", n)
		k := meta.File
		if n%10 == 0 {
			k = meta.Dir
		}
		if _, err := x.c[0].Make(t.Context(), &meta.Make{Parent: i.Ino, Name: name, Kind: k}); err != nil {
			t.Fatal(err)
		}
		want[name] = true
	}
	// Each page from the other server than the one before, removing as it goes.
	for _, plus := range []bool{true, false} {
		seen := map[string]int{}
		var at uint64
		removed := 0
		for page := 0; ; page++ {
			w := dial(t, x.s[page%2], 0, 0)
			var st uint32
			var r *bytes.Reader
			if plus {
				st, r = w.v3(17, d, at, uint64(0), uint32(8192), uint32(32768))
			} else {
				st, r = w.v3(16, d, at, uint64(0), uint32(8192))
			}
			must(t, st, ok, "readdir")
			if n := r.Len() + 4; plus && n > 32768 || !plus && n > 8192 {
				t.Fatalf("%d bytes", n)
			}
			w.post(r)
			var verf uint64
			w.get(r, &verf)
			more, eof := false, false
			first := ""
			for w.get(r, &more); more; w.get(r, &more) {
				var ino uint64
				var name string
				w.get(r, &ino, &name, &at)
				if plus {
					w.post(r)
					var has bool
					var h []byte
					if w.get(r, &has); has {
						w.get(r, &h)
					}
				}
				seen[name]++
				if name[0] != '.' && first == "" {
					first = name
				}
			}
			if w.get(r, &eof); eof {
				break
			}
			if !plus && page%5 == 0 { // of what was had, not the last
				st, _ := w.v3(12, d, first)
				if st == isdir {
					st, _ = w.v3(13, d, first)
				}
				must(t, st, ok, "remove")
				removed++
			}
		}
		for n := range want {
			if seen[n] != 1 {
				t.Errorf("%s was listed %d times", n, seen[n])
			}
		}
		if len(seen) != len(want) {
			t.Errorf("%d listed", len(seen))
		}
		if !plus && removed == 0 {
			t.Error("nothing was removed")
		}
	}
	st, r := a.v3(17, a.mount("/"), uint64(0), uint64(0), uint32(8192), uint32(32768))
	must(t, st, ok, "readdir")
	a.post(r)
	var verf uint64
	var more bool
	var ino uint64
	var names []string
	for a.get(r, &verf, &more); more; a.get(r, &more) {
		var name string
		var at uint64
		a.get(r, &ino, &name, &at)
		a.post(r)
		if a.get(r, &more); more {
			var h []byte
			a.get(r, &h)
		}
		names = append(names, name)
	}
	if !slices.Equal(names, []string{".", "..", "files"}) {
		t.Fatalf("the root lists %q", names)
	}
}

func TestV4(t *testing.T) {
	x := setup(t)
	a, b := dial(t, x.s[0], 3, 4), dial(t, x.s[1], 3, 4)
	a.register("a")
	b.register("b")
	// The root lists the bucket; LOOKUP and LOOKUPP.
	st, r := a.v4(op(24), op(15, "files"), op(10), op(16), op(10), op(24), op(10))
	must(t, st, ok, "lookup")
	var root, up, top []byte
	a.next(r)
	a.next(r)
	a.next(r, &root)
	a.next(r)
	a.next(r, &up)
	a.next(r)
	a.next(r, &top)
	if !bytes.Equal(root, b.mount("/files")) || !bytes.Equal(up, top) {
		t.Fatal("handles differ")
	}
	st, _ = a.v4(op(24), op(16))
	must(t, st, noent, "above the root")

	o, st := a.open4(root, "f", "o", unchecked4())
	must(t, st, ok, "open")
	if o.before == o.after {
		t.Error("a new file doesn't show as new")
	}
	_, st = a.write4(o, o.id, 0, []byte("four"), 0)
	must(t, st, ok, "write")
	st, _ = a.v4(o.put(), op(5, uint64(0), uint32(0)))
	must(t, st, ok, "commit")
	o2, st := b.open4(root, "f", "o", unchecked4())
	must(t, st, ok, "open")
	if o2.before != o2.after || !bytes.Equal(o2.h, o.h) {
		t.Error("a file that was there shows as new")
	}
	st, r = b.v4(o2.put(), op(25, o2.id, uint64(0), uint32(100)))
	must(t, st, ok, "read")
	var eof bool
	var data string
	b.next(r)
	if b.next(r, &eof, &data); data != "four" || !eof {
		t.Fatalf("read %q", data)
	}
	_, st = b.open4(root, "f", "o", guarded4())
	must(t, st, exist, "guarded")
	e, st := b.open4(root, "x", "o", exclusive4(9))
	must(t, st, ok, "exclusive")
	if len(e.set) != 0 {
		t.Errorf("attributes set: %x", e.set)
	}
	_, st = a.open4(root, "x", "o", exclusive4(9)) // the same machine and user
	must(t, st, ok, "exclusive, again")

	// A removed file: its open can be closed.
	st, _ = b.v4(op(22, root), op(28, "f"))
	must(t, st, ok, "remove")
	st, _ = a.v4(o.put(), op(9, []uint32{2}))
	must(t, st, stale, "getattr")
	st, _ = a.v4(o.put(), op(4, uint32(1), o.id))
	must(t, st, ok, "close")
	st, _ = a.v4(op(22, root), op(6, uint32(2), "dir", []uint32{0, 2}, enc(uint32(0711))), op(9, []uint32{0, 2}))
	must(t, st, ok, "mkdir")
	st, _ = a.v4(op(22, root), op(28, "dir"))
	must(t, st, ok, "remove a folder")
	st, _ = a.v4(op(22, root), op(32), op(22, top), op(29, "x", "y"))
	must(t, st, acces, "rename into the root")
}

func TestLocksBetweenServers(t *testing.T) {
	x := setup(t)
	a, b := dial(t, x.s[0], 1, 1), dial(t, x.s[1], 1, 1)
	a.register("a")
	b.register("b")
	root := a.mount("/files")
	oa, st := a.open4(root, "f", "o", unchecked4())
	must(t, st, ok, "open")
	ob, _ := b.open4(root, "f", "o", nil)
	la, st := a.lock4(oa, "p", true, 0, 100)
	must(t, st, ok, "lock")
	_, st = b.lock4(ob, "p", false, 50, 10)
	must(t, st, denied, "lock on the other server")
	lb, st := b.lock4(ob, "p", true, 100, ^uint64(0))
	must(t, st, ok, "lock beside it")
	st, _ = a.v4(oa.put(), op(13, uint32(2), uint64(200), uint64(1), a.who, "p"))
	must(t, st, denied, "test")

	// The lock follows the file, not the name.
	st, _ = b.v3(14, root, "f", root, "g")
	must(t, st, ok, "rename")
	og, st := b.open4(root, "g", "o", nil)
	must(t, st, ok, "open")
	_, st = b.lock4(og, "q", true, 0, 1)
	must(t, st, denied, "lock under the new name")

	// What was written under it is there for who has it next.
	_, st = a.write4(oa, la, 0, []byte("mine"), 0)
	must(t, st, ok, "write")
	st, r := a.v4(oa.put(), op(14, uint32(2), uint32(1), la, uint64(0), uint64(100)))
	must(t, st, ok, "unlock")
	a.next(r)
	_, st = b.lock4(og, "q", true, 0, 1)
	must(t, st, ok, "lock after the unlock")
	if got := b.all(ob.h); string(got) != "mine" {
		t.Fatalf("read %q", got)
	}
	_ = lb

	// A client that comes back anew has lost its locks.
	st, r = b.v4(op(35, [8]byte{2}, "b", uint32(0), "tcp", "", uint32(0)))
	must(t, st, ok, "SETCLIENTID")
	var confirm [8]byte
	b.next(r, &b.who, &confirm)
	b.v4(op(36, b.who, confirm))
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, st = a.lock4(oa, "z", true, 0, ^uint64(0)); st == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the locks stay: %d", st)
		}
	}
}

// TestSessionLost ends a server's session, as the masters do when it has been
// away: its clients' locks are void, and what they wrote under them.
func TestSessionLost(t *testing.T) {
	x := setup(t)
	a, b := dial(t, x.s[0], 1, 1), dial(t, x.s[1], 1, 1)
	a.register("a")
	b.register("b")
	root := a.mount("/files")
	oa, _ := a.open4(root, "locked", "o", unchecked4())
	free, _, _ := a.create(root, "free", 0644)
	la, st := a.lock4(oa, "p", true, 0, 100)
	must(t, st, ok, "lock")
	verf, st := a.write4(oa, la, 0, []byte("under a lock"), 0)
	must(t, st, ok, "write")
	a.write(free, 0, []byte("no lock"), 0)

	x.cluster.State.View(func(v *meta.View) error {
		for _, s := range v.Sessions() {
			if s.Gateway == "nfs0" {
				go x.cluster.Command(t.Context(), meta.NewCommand("session-end", &meta.EndSession{ID: s.ID}))
			}
		}
		return nil
	})
	// Another gets the lock and writes.
	ob, _ := b.open4(root, "locked", "o", nil)
	var lb stateID
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if lb, st = b.lock4(ob, "p", true, 0, 100); st == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the lock stays")
		}
	}
	_, st = b.write4(ob, lb, 0, []byte("THE NEXT ONE"), 2)
	must(t, st, ok, "write by the next")

	// The first server finds out by any change it asks for.
	_, _, st = a.create(root, "any", 0644)
	must(t, st, ok, "create")
	_, st = a.write4(oa, la, 0, []byte("too late"), 0)
	must(t, st, expired, "write under a lost lock")
	st, _ = a.v4(op(30, a.who))
	must(t, st, expired, "renew")
	v2, st := a.commit(oa.h)
	must(t, st, ok, "commit")
	if v2 == verf {
		t.Fatal("data was dropped and the verifier is the same")
	}
	if got := b.all(ob.h); string(got) != "THE NEXT ONE" {
		t.Fatalf("read %q", got)
	}
	_, st = a.commit(free)
	must(t, st, ok, "commit")
	if got := b.all(free); string(got) != "no lock" {
		t.Fatalf("read %q", got)
	}
	// A lock can't be claimed back.
	a.register("a2")
	oa, st = a.open4(root, "locked", "o", nil)
	must(t, st, ok, "open again")
	st, _ = a.v4(oa.put(), lockArgs(oa, a.who, "p", true, true, 0, 100))
	must(t, st, noGrace, "reclaim")
}

// TestSessionLostWhileSaving is TestSessionLost where the server finds out by
// saving the very data that must not be written any more.
func TestSessionLostWhileSaving(t *testing.T) {
	x := setup(t)
	a, b := dial(t, x.s[0], 1, 1), dial(t, x.s[1], 1, 1)
	a.register("a")
	root := a.mount("/files")
	o, _ := a.open4(root, "f", "o", unchecked4())
	id, st := a.lock4(o, "p", true, 0, 100)
	must(t, st, ok, "lock")
	_, st = a.write4(o, id, 0, []byte("under a lock"), 0)
	must(t, st, ok, "write")
	var sess uint64
	x.cluster.State.View(func(v *meta.View) error {
		for _, s := range v.Sessions() {
			if s.Gateway == "nfs0" {
				sess = s.ID
			}
		}
		return nil
	})
	if _, err := x.cluster.Command(t.Context(), meta.NewCommand("session-end", &meta.EndSession{ID: sess})); err != nil {
		t.Fatal(err)
	}
	_, st = b.write(o.h, 0, []byte("THE NEXT ONE"), 2)
	must(t, st, ok, "write by the next")
	if _, st = a.commit(o.h); st != jukebox {
		t.Errorf("commit: %d", st)
	}
	if got := b.all(o.h); string(got) != "THE NEXT ONE" {
		t.Errorf("read %q", got)
	}
}

func TestRestart(t *testing.T) {
	x := setup(t)
	a := dial(t, x.s[0], 1, 1)
	root := a.mount("/files")
	h, _, _ := a.create(root, "f", 0644)
	verf, st := a.write(h, 0, []byte("kept"), 0)
	must(t, st, ok, "write")
	if err := x.s[0].Close(); err != nil { // saves it
		t.Fatal(err)
	}
	s, err := Start(x.c[0], Options{Listen: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a = dial(t, s, 1, 1)
	if got := a.all(h); string(got) != "kept" {
		t.Fatalf("read %q", got)
	}
	if v2, _ := a.commit(h); v2 == verf {
		t.Fatal("the verifier is the same after a restart")
	}
}

func TestAllowed(t *testing.T) {
	x := setup(t)
	s, err := Start(x.c[0], Options{Listen: "127.0.0.1:0", Allow: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := net.Dial("tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("let in: %v", err)
	}
}

func TestPanic(t *testing.T) {
	x := setup(t)
	a := dial(t, x.s[0], 1, 1)
	root := a.mount("/files")
	x.failing(func(what string) error {
		if what == "query:lookup" {
			panic("made to")
		}
		return nil
	})
	if _, err := a.call(100003, 3, 3, enc(root, "f")); err == nil {
		t.Fatal("no error")
	}
	x.failing(nil)
	if _, st := a.lookup(root, "f"); st != noent {
		t.Fatalf("status %d", st)
	}
}
