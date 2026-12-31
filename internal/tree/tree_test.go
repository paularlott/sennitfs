package tree_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/clienttest"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/tree"
)

type rig struct {
	*testing.T
	c  *clienttest.Cluster
	s  *client.Client
	mu *sync.Mutex

	clock int64
	on    *atomic.Pointer[func(string) error]
}

// fail sets what the cluster's Fail does from now on. Clients are busy by
// themselves all the time, so Fail can't be set itself.
func (r *rig) fail(f func(string) error) { r.on.Store(&f) }

func setup(t *testing.T, servers, copies int) *rig {
	t.Parallel()
	c, err := clienttest.New(t.TempDir(), servers, 4096)
	if err != nil {
		t.Fatal(err)
	}
	on := &atomic.Pointer[func(string) error]{}
	c.Fail = func(what string) error {
		if f := on.Load(); f != nil && *f != nil {
			return (*f)(what)
		}
		return nil
	}
	r := &rig{T: t, c: c, s: c.Client("cp"), mu: &sync.Mutex{}, on: on}
	t.Cleanup(func() {
		r.fail(nil)
		if p := c.Check(); len(p) > 0 {
			t.Error("the state is wrong: ", p)
		}
		r.s.Close()
		c.Close()
	})
	_, err = r.s.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: copies})
	r.must(err)
	return r
}

func (r *rig) must(err error) {
	r.Helper()
	if err != nil {
		r.Fatal(err)
	}
}

func (r *rig) at(p string) *meta.Inode {
	r.Helper()
	b, rest, _ := strings.Cut(p, "/")
	x, err := r.s.Bucket(r.Context(), b)
	r.must(err)
	i, err := r.s.Inode(r.Context(), x.Root)
	for name := range strings.SplitSeq(rest, "/") {
		if name != "" && err == nil {
			i, err = r.s.Lookup(r.Context(), i.Ino, name)
		}
	}
	if err != nil {
		r.Fatal(p, err)
	}
	return i
}

// make makes something with a mode, owner and time of its own.
func (r *rig) make(p string, kind meta.Kind, content string) *meta.Inode {
	r.Helper()
	m := &meta.Make{Parent: r.at(path.Dir(p)).Ino, Name: path.Base(p), Kind: kind, Mode: 0600 + uint32(len(p)%64), UID: uint32(len(p)), GID: 7}
	if kind == meta.Symlink {
		m.Target = content
	}
	i, err := r.s.Make(r.Context(), m)
	r.must(err)
	if kind == meta.File && content != "" {
		r.write(i.Ino, content)
	}
	return i
}

func (r *rig) write(ino uint64, content string) {
	r.Helper()
	r.clock++
	_, err := r.s.WriteAt(r.Context(), ino, []client.Span{{Data: []byte(content)}}, r.clock)
	r.must(err)
}

func (r *rig) time(p string, at int64) {
	r.Helper()
	_, err := r.s.SetAttr(r.Context(), &meta.SetAttr{Ino: r.at(p).Ino, Attrs: meta.Attrs{Mtime: &at}})
	r.must(err)
}

// all describes everything in a folder, and the folder itself as "".
func (r *rig) all(p string) map[string]string {
	r.Helper()
	out := map[string]string{}
	var walk func(i *meta.Inode, at string)
	walk = func(i *meta.Inode, at string) {
		what := fmt.Sprintf("%d %o %d:%d %d %s", i.Kind, i.Mode, i.UID, i.GID, i.Mtime, i.Target)
		if i.Kind == meta.File {
			b := make([]byte, i.Size+1)
			n, _, err := r.s.ReadAt(r.Context(), i.Ino, b, 0)
			if err != nil && err != io.EOF || uint64(n) != i.Size {
				r.Fatal(at, n, i.Size, err)
			}
			what += string(b[:n])
		}
		out[at] = what
		if i.Kind == meta.Dir {
			l, err := r.s.ReadDir(r.Context(), i.Ino, "", 2000)
			r.must(err)
			for _, x := range l.List {
				walk(x, path.Join(at, x.Name))
			}
		}
	}
	walk(r.at(p), "")
	return out
}

func (r *rig) same(got, want map[string]string) {
	r.Helper()
	if maps.Equal(got, want) {
		return
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if got[k] != want[k] {
			r.Errorf("%q is %.80q, not %.80q", k, got[k], want[k])
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			r.Errorf("%q is there too", k)
		}
	}
}

// byEach has all looked at and copied one by one, and counted.
var byEach = tree.Options{Say: func(string, string) {}}

func (r *rig) cp(from, to string, o tree.Options) *tree.Result {
	r.Helper()
	res, err := tree.Copy(r.Context(), r.s, from, to, o)
	r.must(err)
	return res
}

func exclude(t testing.TB, l ...string) (f tree.Filter) {
	for _, p := range l {
		if err := f.Exclude(p); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestCopy(t *testing.T) {
	r := setup(t, 2, 2)
	r.make("demo/src", meta.Dir, "")
	r.make("demo/src/empty", meta.Dir, "")
	r.make("demo/src/none", meta.File, "")
	big := strings.Repeat("0123456789abcdef", 1200*4096/16) + "end" // more pieces than one change can have
	r.make("demo/src/big", meta.File, big)
	r.make("demo/src/link", meta.Symlink, "../x")
	r.make("demo/src/d", meta.Dir, "")
	for n := range 450 { // more than one request
		r.make(fmt.Sprintf("demo/src/d/f%d", n), meta.File, strings.Repeat(fmt.Sprint(n, " "), n*3))
	}
	hole := r.make("demo/src/hole", meta.File, "")
	_, err := r.s.WriteAt(t.Context(), hole.Ino, []client.Span{{Off: 50000, Data: []byte("x")}}, 1)
	r.must(err)
	suid, kind := uint32(04755), "text/x"
	_, err = r.s.SetAttr(t.Context(), &meta.SetAttr{Ino: hole.Ino, Attrs: meta.Attrs{Mode: &suid, Type: &kind, Meta: map[string]string{"a": "b"}}})
	r.must(err)
	for n, p := range []string{"d/f1", "link", "none", "big", "empty", "d", ""} {
		r.time(path.Join("demo/src", p), int64(1000+n))
	}
	want := r.all("demo/src")

	dry := r.cp("demo/src", "demo/a/b", tree.Options{DryRun: true})
	if l := r.all("demo"); len(l) != len(want)+1 {
		t.Error("a dry run made something")
	}
	stored := 0
	r.fail(func(what string) error {
		if strings.HasPrefix(what, "put:") || strings.HasPrefix(what, "get:") {
			r.mu.Lock()
			stored++
			r.mu.Unlock()
		}
		return nil
	})
	res := r.cp("demo/src/", "/demo/a/b/", byEach)
	r.fail(nil)
	if stored > 0 {
		t.Error("content was moved, times:", stored)
	}
	if *res != *dry || res.Files != 453 || res.Folders != 2 || res.Links != 1 {
		t.Errorf("%+v, and the dry run said %+v", res, dry)
	}
	r.same(r.all("demo/a/b"), want)
	if i := r.at("demo/a/b/hole"); i.Type != "text/x" || i.Meta["a"] != "b" {
		t.Error("lost:", i)
	}
	// Again there is nothing to do.
	r.fail(func(what string) error {
		if what == "command:copy" {
			return errors.New("copied again")
		}
		return nil
	})
	if res = r.cp("demo/src", "demo/a/b", tree.Options{}); res.Same != 454 || res.Files+res.Changed != 0 {
		t.Errorf("again: %+v", res)
	}
	r.fail(nil)

	// They are separate files.
	r.write(r.at("demo/a/b/big").Ino, "changed")
	r.write(r.at("demo/src/d/f9").Ino, "changed as well")
	if got := r.all("demo/src"); got["big"] != want["big"] {
		t.Error("the source changed")
	}
	if got := r.all("demo/a/b"); got["d/f9"] != want["d/f9"] {
		t.Error("the copy changed")
	}
	r.cp("demo/src", "demo/a/b", tree.Options{})
	r.same(r.all("demo/a/b"), r.all("demo/src"))

	// Without the source the copy is whole.
	uid := uint32(33)
	r.cp("demo/src", "demo/c", tree.Options{UID: &uid, GID: &uid})
	want = r.all("demo/src")
	for k, v := range want {
		f := strings.SplitN(v, " ", 4)
		want[k] = f[0] + " " + f[1] + " 33:33 " + f[3]
	}
	r.same(r.all("demo/c"), want)
	for _, p := range []string{"demo/src/big", "demo/src/d/f8"} {
		r.must(r.s.Remove(t.Context(), r.at(path.Dir(p)).Ino, path.Base(p), false))
	}
	r.same(r.all("demo/c"), want)
}

func TestRefused(t *testing.T) {
	r := setup(t, 1, 1)
	r.make("demo/a", meta.Dir, "")
	r.make("demo/a/b", meta.Dir, "")
	r.make("demo/a/f", meta.File, "x")
	for _, x := range [][2]string{{"demo/a", "demo/a"}, {"demo/a", "demo/a/b"}, {"demo/a", "demo/a/b/new/er"}, {"demo/a/b", "demo/a"},
		{"demo", "demo/x"}, {"demo/none", "demo/x"}, {"none", "demo"}, {"demo/a", "none"}, {"demo/a/f", "demo/x"}, {"demo/a", "demo/a/f"}, {"", "demo"}, {"demo", ""}} {
		if _, err := tree.Copy(t.Context(), r.s, x[0], x[1], tree.Options{Delete: true}); err == nil {
			t.Error("copied", x)
		}
	}
	if l := r.all("demo"); len(l) != 4 {
		t.Error("there are", l)
	}
	r.cp("demo/a/b", "demo/a/c", tree.Options{}) // side by side
	// A folder isn't replaced unless told to.
	r.make("demo/a/b/x", meta.File, "file")
	r.make("demo/a/c/x", meta.Dir, "")
	r.make("demo/a/c/x/y", meta.File, "in it")
	if _, err := tree.Copy(t.Context(), r.s, "demo/a/b", "demo/a/c", tree.Options{}); err == nil || !strings.Contains(err.Error(), "--delete") {
		t.Error(err)
	}
	r.cp("demo/a/b", "demo/a/c", tree.Options{Delete: true})
	r.same(r.all("demo/a/c"), r.all("demo/a/b"))
}

// Whatever is in both folders, the copy comes out as the rules say, also when
// requests and answers get lost.
func TestRandomCopies(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := setup(t, 1, 1)
			rnd := rand.New(rand.NewPCG(3, seed))
			var fill func(p string, depth int)
			fill = func(p string, depth int) {
				r.make(p, meta.Dir, "")
				for _, n := range []string{"a", "b", "c", "x.log", ".git", "e"} {
					q := path.Join(p, n)
					switch k := rnd.IntN(8); {
					case k < 2 && depth < 3:
						fill(q, depth+1)
					case k < 5:
						r.make(q, meta.File, strings.Repeat("z", rnd.IntN(3)*3000)+fmt.Sprint(rnd.IntN(3)))
						r.time(q, int64(rnd.IntN(2)+1)*1000)
					case k < 6:
						r.make(q, meta.Symlink, fmt.Sprint(rnd.IntN(2)))
					}
				}
			}
			fill("demo/src", 0)
			fill("demo/dst", 0)
			del := seed%2 == 0
			o := tree.Options{Delete: del, All: true}
			if seed%3 > 0 {
				o.Exclude = exclude(t, ".git", "/a/b", "*.log")
			}
			src, dst := r.all("demo/src"), r.all("demo/dst")
			lost := rand.New(rand.NewPCG(4, seed))
			r.fail(func(what string) error {
				r.mu.Lock()
				defer r.mu.Unlock()
				if lost.IntN(4) == 0 {
					return errors.New("lost")
				}
				return nil
			})
			blocked := map[string]bool{} // by a folder with something excluded in it
			o.Failed = func(p, why string) { blocked[p] = true }
			_, err := tree.Copy(t.Context(), r.s, "demo/src", "demo/dst", o)
			r.fail(nil)
			dir := func(m map[string]string, k string) bool { return strings.HasPrefix(m[k], "2 ") }
			out := func(m map[string]string, k string) bool {
				for d := k; d != "." && d != ""; d = path.Dir(d) {
					if o.Exclude.Out(d, dir(m, d)) {
						return true
					}
				}
				return false
			}
			if err != nil {
				for k := range src { // the only reason
					if _, ok := dst[k]; ok && dir(dst, k) && !dir(src, k) && !out(src, k) {
						return
					}
				}
				t.Fatal(err)
			}
			want := map[string]string{}
			for k, v := range src {
				if !out(src, k) {
					want[k] = v
				}
			}
			for k, v := range dst {
				if _, ok := want[k]; ok {
					continue
				}
				under := false // a file took the place of a folder above it
				for d := path.Dir(k); d != "."; d = path.Dir(d) {
					if _, ok := want[d]; ok && !dir(want, d) {
						under = true
					}
				}
				if !under && (!del || out(dst, k)) {
					want[k] = v
				}
			}
			got := r.all("demo/dst")
			// A folder stays for something excluded in it, with a new time.
			for k := range got {
				if _, ok := want[k]; !ok && dir(dst, k) {
					for x := range want {
						if strings.HasPrefix(x, k+"/") {
							want[k] = got[k]
						}
					}
				}
			}
			for p := range blocked {
				kept := false
				for k := range dst {
					kept = kept || strings.HasPrefix(k, p+"/") && out(dst, k)
				}
				if !del || !kept || dir(want, p) || !dir(dst, p) {
					t.Error("not copied:", p)
				}
				for _, m := range []map[string]string{got, want} {
					maps.DeleteFunc(m, func(k, _ string) bool { return k == p || strings.HasPrefix(k, p+"/") })
				}
			}
			r.same(got, want)
		})
	}
}

// It ends in the middle and is run again.
func TestInterrupted(t *testing.T) {
	r := setup(t, 1, 1)
	r.make("demo/src", meta.Dir, "")
	for d := range 30 {
		r.make(fmt.Sprint("demo/src/d", d), meta.Dir, "")
		for n := range 30 {
			r.make(fmt.Sprintf("demo/src/d%d/%d", d, n), meta.File, fmt.Sprint(d, n))
		}
	}
	want := r.all("demo/src")
	ends := 0
	for n := 1; ; n++ {
		ctx, cancel := context.WithCancel(t.Context())
		left := n
		r.fail(func(what string) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			if strings.Contains(what, "command:copy") {
				if left--; left == 0 {
					cancel()
				}
			}
			return nil
		})
		_, err := tree.Copy(ctx, r.s, "demo/src", "demo/dst", byEach)
		cancel()
		r.fail(nil)
		if err == nil {
			break
		}
		ends++
		for k, v := range r.all("demo/dst") {
			if strings.HasPrefix(v, "1 ") && v != want[k] {
				t.Fatalf("%s is %q", k, v)
			}
		}
	}
	if ends == 0 {
		t.Error("it never ended early")
	}
	r.same(r.all("demo/dst"), want)
}

// Where the other bucket asks for more copies, the content is stored again.
func TestOtherBucket(t *testing.T) {
	r := setup(t, 3, 1)
	for _, b := range []meta.CreateBucket{{Name: "same", Copies: 1}, {Name: "more", Copies: 3}} {
		_, err := r.s.CreateBucket(t.Context(), &b)
		r.must(err)
	}
	r.make("demo/src", meta.Dir, "")
	for n := range 20 {
		r.make(fmt.Sprint("demo/src/", n), meta.File, strings.Repeat(fmt.Sprint(n, " "), 1000*n))
	}
	for _, b := range []string{"same", "more"} {
		r.cp("demo/src", b, tree.Options{})
		r.same(r.all(b), r.all("demo/src"))
	}
}

// Others change and delete files meanwhile: each copy is one that was whole.
func TestChangingSource(t *testing.T) {
	t.Run("each", func(t *testing.T) { testChangingSource(t, byEach) })
	t.Run("whole", func(t *testing.T) { testChangingSource(t, tree.Options{}) })
}

func testChangingSource(t *testing.T, o tree.Options) {
	r := setup(t, 1, 1)
	r.make("demo/src", meta.Dir, "")
	for n := range 300 {
		r.make(fmt.Sprint("demo/src/", n), meta.File, strings.Repeat("a", 5000))
	}
	src := r.at("demo/src").Ino
	other := r.c.Client("other")
	defer other.Close()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			i, err := other.Lookup(t.Context(), src, fmt.Sprint(n%250))
			if err != nil {
				continue
			}
			if n%7 == 0 {
				err = other.Remove(t.Context(), src, i.Name, false)
			} else {
				_, err = other.WriteAt(t.Context(), i.Ino, []client.Span{{Data: bytes.Repeat([]byte{byte('a' + n%20)}, 5000)}}, 1)
			}
			if err != nil {
				t.Error(err)
				return
			}
		}
	})
	for n := range 10 {
		r.cp("demo/src", fmt.Sprint("demo/dst", n), o)
	}
	close(stop)
	wg.Wait()
	for n := range 10 {
		got := r.all(fmt.Sprint("demo/dst", n))
		for k, v := range got {
			if c := v[strings.LastIndexByte(v, ' ')+1:]; k != "" && (len(c) != 5000 || strings.Trim(c, c[:1]) != "") {
				t.Errorf("%s is mixed: %.100q", k, v)
			}
		}
		if len(got) < 51 {
			t.Error("only", len(got))
		}
	}
}

// Whatever is done to a copy or to its source afterwards, the other stays as it
// is, also once what only the changed one used has been cleared away.
func TestCopyStaysApart(t *testing.T) {
	t.Run("each", func(t *testing.T) { testCopyStaysApart(t, byEach) })
	t.Run("whole", func(t *testing.T) { testCopyStaysApart(t, tree.Options{}) })
}

func testCopyStaysApart(t *testing.T, o tree.Options) {
	r := setup(t, 2, 2)
	now := time.Now()
	r.c.Now = func() time.Time { return now }
	const cs = 4096
	names := []string{"patch", "append", "cut", "grow", "attrs", "replace", "remove", "rename", "same"}
	fill := func(dir string) {
		r.make(dir, meta.Dir, "")
		r.make(dir+"/sub", meta.Dir, "")
		for n, name := range names {
			r.make(dir+"/"+name, meta.File, strings.Repeat(fmt.Sprint(name, n, " "), 1500))
		}
		r.make(dir+"/sub/f", meta.File, "below")
	}
	change := func(dir string) {
		at := func(n string) *meta.Inode { return r.at(dir + "/" + n) }
		put := func(n string, off int64, b string) {
			_, err := r.s.WriteAt(t.Context(), at(n).Ino, []client.Span{{Off: off, Data: []byte(b)}}, 5)
			r.must(err)
		}
		size := func(n string, to int64) {
			_, err := r.s.Truncate(t.Context(), at(n).Ino, to, 5)
			r.must(err)
		}
		put("patch", cs+10, "soon replaced, and then used by nobody")
		put("patch", cs+10, "XYZ")
		put("append", int64(at("append").Size), "more")
		size("cut", cs/2)
		size("grow", 100*cs)
		mode, uid := uint32(0777), uint32(99)
		_, err := r.s.SetAttr(t.Context(), &meta.SetAttr{Ino: at("attrs").Ino, Attrs: meta.Attrs{Mode: &mode, UID: &uid}})
		r.must(err)
		r.make(dir+"/new", meta.File, "new content")
		d := r.at(dir).Ino
		_, err = r.s.Rename(t.Context(), &meta.Rename{FromParent: d, FromName: "new", ToParent: d, ToName: "replace"})
		r.must(err)
		_, err = r.s.Rename(t.Context(), &meta.Rename{FromParent: d, FromName: "rename", ToParent: at("sub").Ino, ToName: "renamed"})
		r.must(err)
		r.must(r.s.Remove(t.Context(), d, "remove", false))
	}
	// clear does what the active master does over the next days.
	clear := func() {
		now = now.Add(48 * time.Hour)
		var gone []uint64
		var unused []meta.Hash
		view := func(fn func(v *meta.View)) {
			r.must(r.c.State.View(func(v *meta.View) error { fn(v); return nil }))
		}
		view(func(v *meta.View) { gone = v.ToPurge(now.UnixNano(), 1000) })
		if len(gone) == 0 {
			t.Error("nothing to purge")
		}
		for _, i := range gone {
			r.c.Apply(meta.NewCommand("purge", &meta.Purge{Ino: i}))
		}
		now = now.Add(48 * time.Hour)
		view(func(v *meta.View) {
			for _, c := range v.Chunks(nil, 10000) {
				unused = append(unused, c.Hash) // those in use are refused
			}
		})
		r.c.Apply(meta.NewCommand("condemn-unused", &meta.CondemnUnused{Hashes: unused}))
		view(func(v *meta.View) {
			left := v.Chunks(nil, 10000)
			if len(left) == len(unused) {
				t.Error("no chunk was let go")
			}
			for _, c := range left {
				if len(c.Copies) != 2 || slices.ContainsFunc(c.Copies, v.IsCondemned) {
					t.Error("a chunk in use has lost copies:", c)
				}
			}
		})
		// One that has nothing in memory.
		r.s.Close()
		r.s = r.c.Client(fmt.Sprint("after", now.Unix()))
	}
	for _, changed := range []string{"copy", "source"} {
		src, dst := "demo/s-"+changed, "demo/d-"+changed
		fill(src)
		r.cp(src, dst, o)
		want := r.all(src)
		r.same(r.all(dst), want)
		one, other := dst, src
		if changed == "source" {
			one, other = src, dst
		}
		change(one)
		r.same(r.all(other), want)
		if after := r.all(one); after["patch"] == want["patch"] || after["same"] != want["same"] {
			t.Error("the changes weren't made")
		}
		clear()
		r.same(r.all(other), want)
	}
}

// Each name of a file becomes a file of its own, as with rsync -a. What isn't a
// file is copied as what it is, but devices only for root.
func TestLinkedAndSpecial(t *testing.T) {
	r := setup(t, 1, 1)
	r.make("demo/s", meta.Dir, "")
	f := r.make("demo/s/a", meta.File, "content")
	_, err := r.s.Link(t.Context(), f.Ino, r.at("demo/s").Ino, "b")
	r.must(err)
	r.make("demo/s/fifo", meta.Fifo, "")
	r.make("demo/s/sock", meta.Socket, "")
	_, err = r.s.Make(t.Context(), &meta.Make{Parent: r.at("demo/s").Ino, Name: "null", Kind: meta.CharDev, Rdev: 1<<32 | 3})
	r.must(err)
	res := r.cp("demo/s", "demo/d", byEach)
	if res.Files != 2 || res.Links != 3 {
		t.Errorf("%+v", res)
	}
	r.same(r.all("demo/d"), r.all("demo/s"))
	if a, b := r.at("demo/d/a"), r.at("demo/d/b"); a.Ino == b.Ino || a.Nlink() != 1 || b.Nlink() != 1 || r.at("demo/d/null").Rdev != 1<<32|3 {
		t.Errorf("%+v, %+v", a, b)
	}
	if res = r.cp("demo/s", "demo/d", tree.Options{}); res.Files+res.Links+res.Changed != 0 {
		t.Errorf("again: %+v", res)
	}
	r.own("demo", 5, 5, 0777)
	r.own("demo/s", 5, 5, 0755)
	r.own("demo/s/a", 5, 5, 0644)
	failed := ""
	_, err = tree.Copy(t.Context(), r.s, "demo/s", "demo/u", tree.Options{As: &tree.Who{UID: 5, GID: 5}, Failed: func(p, why string) { failed += p + " " }})
	if failed != "null " {
		t.Errorf("a user couldn't copy %q (%v)", failed, err)
	}
}
