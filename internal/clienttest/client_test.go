package clienttest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

const cs = 4096

func setup(t *testing.T) (*Cluster, *client.Client, *meta.Bucket) {
	t.Helper()
	c, err := New(t.TempDir(), 4, cs)
	if err != nil {
		t.Fatal(err)
	}
	cl := c.Client("a")
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, p := range c.Check() {
			t.Errorf("state: %s", p)
		}
		cl.Close()
		c.Close()
	})
	return c, cl, b
}

func put(t *testing.T, cl *client.Client, b *meta.Bucket, path string, data []byte) *meta.Inode {
	t.Helper()
	i, err := tryPut(t.Context(), cl, b, path, data)
	if err != nil {
		t.Fatalf("put %s: %v", path, err)
	}
	return i
}

func tryPut(ctx context.Context, cl *client.Client, b *meta.Bucket, path string, data []byte) (*meta.Inode, error) {
	x, err := cl.Build(ctx, b, bytes.NewReader(data), false)
	if err != nil {
		return nil, err
	}
	return cl.Put(ctx, &meta.PutObject{Bucket: b.Name, Path: path, ETag: x.ETag(), UID: 1000, GID: 1000}, x)
}

func content(t *testing.T, cl *client.Client, i *meta.Inode) []byte {
	t.Helper()
	r := cl.Reader(t.Context(), i, 0, int64(i.Size))
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func random(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

func want(t *testing.T, err error, c meta.Code) {
	t.Helper()
	if meta.CodeOf(err) != c {
		t.Fatalf("got %v, want %q", err, c)
	}
}

func TestSizesAndRanges(t *testing.T) {
	_, cl, b := setup(t)
	for _, n := range []int{0, 1, cs - 1, cs, cs + 1, 3 * cs, 17*cs + 5, 40*cs + 1} {
		data := random(n)
		i := put(t, cl, b, fmt.Sprintf("dir/f%d", n), data)
		if got := content(t, cl, i); !bytes.Equal(got, data) {
			t.Fatalf("size %d came back different", n)
		}
		for range 5 {
			if n < 2 {
				break
			}
			off := rand.IntN(n)
			l := rand.IntN(n-off) + 1
			r := cl.Reader(t.Context(), i, int64(off), int64(l))
			got, err := io.ReadAll(r)
			r.Close()
			if err != nil || !bytes.Equal(got, data[off:off+l]) {
				t.Fatalf("range %d+%d of %d: %v", off, l, n, err)
			}
		}
	}
}

// TestRandomWrites compares files written in all sorts of ways with a copy in
// memory, by two servers.
func TestRandomWrites(t *testing.T) {
	c, cl, b := setup(t)
	cl2 := c.Client("b")
	defer cl2.Close()
	testRandomWrites(t, c, b, cl, cl2, 10)
}

// The same with servers that remember, and files long enough that where their
// content is is kept apart.
func TestRandomWritesRemembering(t *testing.T) {
	c, _, b := setup(t)
	x, y := c.remembering("x", 1000), c.remembering("y", 1000)
	defer x.Close()
	defer y.Close()
	testRandomWrites(t, c, b, x, y, 60)
}

func testRandomWrites(t *testing.T, c *Cluster, b *meta.Bucket, cl, cl2 *client.Client, long int) {
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File, Mode: 0640, UID: 5, GID: 6})
	if err != nil {
		t.Fatal(err)
	}
	var model []byte
	for n := range 400 {
		x := []*client.Client{cl, cl2}[n%2]
		switch rand.IntN(5) {
		case 0:
			size := rand.IntN(long * cs * 6 / 5)
			if _, err := x.Truncate(t.Context(), i.Ino, int64(size), 0); err != nil {
				t.Fatal(err)
			}
			if size <= len(model) {
				model = slices.Clone(model[:size])
			} else {
				model = append(model, make([]byte, size-len(model))...)
			}
		case 1:
			p := make([]byte, rand.IntN(3*cs)+1)
			off := rand.IntN(len(model) + 100)
			c.Heard() // what is written is right without
			got, now, err := x.ReadAt(t.Context(), i.Ino, p, int64(off))
			if err != nil && err != io.EOF {
				t.Fatal(err)
			}
			end := min(off+len(p), len(model))
			if off < len(model) && !bytes.Equal(p[:got], model[off:end]) || int(now.Size) != len(model) {
				t.Fatalf("step %d: read %d+%d differs", n, off, len(p))
			}
		default:
			var spans []client.Span
			for range rand.IntN(3) + 1 {
				s := client.Span{Off: int64(rand.IntN(long * cs)), Data: random(rand.IntN(2*cs) + 1)}
				spans = append(spans, s)
				if end := int(s.Off) + len(s.Data); end > len(model) {
					model = append(model, make([]byte, end-len(model))...)
				}
				copy(model[s.Off:], s.Data)
			}
			if _, err := x.WriteAt(t.Context(), i.Ino, spans, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.Heard()
	now, _ := cl.Inode(t.Context(), i.Ino)
	if !bytes.Equal(content(t, cl, now), model) {
		t.Fatal("content differs at the end")
	}
	if now.Mode != 0640 || now.UID != 5 || now.GID != 6 {
		t.Fatalf("attributes changed: %+v", now)
	}
}

// Two servers write different bytes of the same chunk at the same time. Every
// write that was acknowledged has to be there.
func TestWritersInOneChunk(t *testing.T) {
	c, _, b := setup(t)
	cl0 := c.Client("x")
	i, err := cl0.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := range 4 {
		cl := c.Client(fmt.Sprint("w", w))
		defer cl.Close()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 50 {
				if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Off: int64(4*k + w), Data: []byte{byte(w + 1)}}}, 0); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	p := make([]byte, 200)
	if _, _, err := cl0.ReadAt(t.Context(), i.Ino, p, 0); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	for k, x := range p {
		if x != byte(k%4+1) {
			t.Fatalf("byte %d is %d: a write was lost", k, x)
		}
	}
	cl0.Close()
}

// Answers are lost, and requests repeated. Each change has to be made once.
func TestLostAnswers(t *testing.T) {
	c, cl, b := setup(t)
	lost, row := 0, 0
	c.Fail = func(what string) error {
		if strings.HasPrefix(what, "after:command:") {
			// Not so many in a row that the client gives up, as it should then.
			if rand.IntN(2) == 0 && row < 8 {
				lost, row = lost+1, row+1
				return errors.New("the connection broke")
			}
			row = 0
		}
		return nil
	}
	for n := range 60 {
		name := fmt.Sprint("n", n)
		if _, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: name, Kind: meta.File}); err != nil {
			t.Fatalf("make: %v", err) // Exists would mean it was done twice
		}
		if _, err := cl.Rename(t.Context(), &meta.Rename{FromParent: b.Root, FromName: name, ToParent: b.Root, ToName: name + "x"}); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if err := cl.Remove(t.Context(), b.Root, name+"x", false); err != nil {
			t.Fatalf("remove: %v", err)
		}
	}
	if lost < 50 {
		t.Fatalf("only %d answers were lost", lost)
	}
}

func TestDedupAndTargets(t *testing.T) {
	c, cl, b := setup(t)
	data := random(3 * cs)
	put(t, cl, b, "one", data)
	total := func() (n int) {
		for _, s := range []string{"s1", "s2", "s3", "s4"} {
			n += c.Stored(s)
		}
		return n
	}
	if n := total(); n != 6 {
		t.Fatalf("%d copies of 3 chunks for 2 machines", n)
	}
	put(t, cl, b, "two", data)
	if n := total(); n != 6 {
		t.Fatalf("the same content was stored again: %d", n)
	}
	// A bucket that asks for more gets more before the write is acknowledged.
	b3, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "three", Copies: 3})
	if err != nil {
		t.Fatal(err)
	}
	put(t, cl, b3, "one", data)
	if n := total(); n != 9 {
		t.Fatalf("%d copies, want 9", n)
	}
	b9, _ := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "nine", Copies: 9})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := tryPut(ctx, cl, b9, "one", data); err == nil {
		t.Fatal("wrote with fewer machines than the bucket asks for")
	}
}

func TestServerFailsDuringPut(t *testing.T) {
	c, cl, b := setup(t)
	c.Fail = func(what string) error {
		if what == "put:s1" || what == "get:s2" {
			return errors.New("down")
		}
		return nil
	}
	data := random(20 * cs)
	i := put(t, cl, b, "f", data)
	if !bytes.Equal(content(t, c.Client("fresh"), i), data) {
		t.Fatal("content differs")
	}
	if c.Stored("s1") != 0 {
		t.Fatal("s1 has something")
	}
}

func TestConditions(t *testing.T) {
	_, cl, b := setup(t)
	mk := func(r meta.PutObject, s string) (*meta.Inode, error) {
		x, err := cl.Build(t.Context(), b, strings.NewReader(s), false)
		if err != nil {
			t.Fatal(err)
		}
		r.Bucket, r.Path, r.ETag = b.Name, "a/b", x.ETag()
		return cl.Put(t.Context(), &r, x)
	}
	one, err := mk(meta.PutObject{IfAbsent: true}, "one")
	want(t, err, meta.OK)
	_, err = mk(meta.PutObject{IfAbsent: true}, "two")
	want(t, err, meta.Changed)
	_, err = mk(meta.PutObject{IfMatch: "nonsense"}, "two")
	want(t, err, meta.Changed)
	_, err = mk(meta.PutObject{IfMatch: one.Tag()}, "two")
	want(t, err, meta.OK)
	// The replaced file can still be read by who has it open.
	if got := content(t, cl, one); string(got) != "one" {
		t.Fatalf("the replaced file reads %q", got)
	}
	_, err = tryPut(t.Context(), cl, b, "a", nil)
	want(t, err, meta.IsDir)
	_, err = tryPut(t.Context(), cl, b, "a/b/c", nil)
	want(t, err, meta.NotDir)
	want(t, cl.RemoveObject(t.Context(), &meta.RemoveObject{Bucket: b.Name, Path: "a/b"}), meta.OK)
	_, err = cl.Lookup(t.Context(), b.Root, "a")
	want(t, err, meta.NoEntry) // the folder was only there for it
}

func TestNames(t *testing.T) {
	_, cl, b := setup(t)
	ctx := t.Context()
	mk := func(p uint64, n string, k meta.Kind) *meta.Inode {
		i, err := cl.Make(ctx, &meta.Make{Parent: p, Name: n, Kind: k, Mode: 0755})
		want(t, err, meta.OK)
		return i
	}
	mv := func(fp uint64, fn string, tp uint64, tn string) error {
		_, err := cl.Rename(ctx, &meta.Rename{FromParent: fp, FromName: fn, ToParent: tp, ToName: tn})
		return err
	}
	d1, d2 := mk(b.Root, "d1", meta.Dir), mk(b.Root, "d2", meta.Dir)
	sub := mk(d1.Ino, "sub", meta.Dir)
	f := mk(sub.Ino, "f", meta.File)
	_, err := cl.Make(ctx, &meta.Make{Parent: b.Root, Name: "d1", Kind: meta.File})
	want(t, err, meta.Exists)
	want(t, mv(b.Root, "d1", sub.Ino, "x"), meta.Invalid) // into itself
	want(t, mv(b.Root, "d1", b.Root, "d2"), meta.OK)      // over an empty folder
	_, err = cl.Inode(ctx, d2.Ino)
	want(t, err, meta.Stale)
	i, err := cl.Path(ctx, b.Name, "d2/sub/f")
	want(t, err, meta.OK)
	if i.Ino != f.Ino {
		t.Fatal("another file")
	}
	d3 := mk(b.Root, "d3", meta.Dir)
	want(t, mv(b.Root, "d3", b.Root, "d2"), meta.NotEmpty)
	want(t, mv(sub.Ino, "f", b.Root, "d3"), meta.IsDir)
	want(t, mv(b.Root, "d3", sub.Ino, "f"), meta.NotDir)
	want(t, cl.Remove(ctx, b.Root, "d2", true), meta.NotEmpty)
	want(t, cl.Remove(ctx, b.Root, "d3", false), meta.IsDir)
	want(t, cl.Remove(ctx, sub.Ino, "f", true), meta.NotDir)
	want(t, cl.Remove(ctx, b.Root, "d3", true), meta.OK)
	up, err := cl.Lookup(ctx, sub.Ino, "..")
	want(t, err, meta.OK)
	if up.Ino != d1.Ino {
		t.Fatalf(".. is %d", up.Ino)
	}
	_ = d3
}

// Listings are compared with sorting all the keys, for every prefix, start and
// page size.
func TestList(t *testing.T) {
	_, cl, b := setup(t)
	keys := []string{"a-b", "a/1", "a/2/x", "a/2/y", "a/2-", "a.txt", "b", "c/d/e/f", "c/d/e/g", "c/d0", "zz/é", "a0", "e/"}
	for _, k := range keys {
		put(t, cl, b, k, nil)
	}
	slices.Sort(keys)
	for _, prefix := range []string{"", "a", "a/", "a/2", "a/2/", "c/d", "c/d/", "c/d/e/", "nothing", "zz/", "e", "e/", "b/"} {
		for _, delim := range []string{"", "/"} {
			for _, after := range append([]string{"", "a/", "a/2/", "a/2/x", "c/", "c/d/e/", "a/1zz", "zzz"}, keys...) {
				var model []string
				for _, k := range keys {
					if !strings.HasPrefix(k, prefix) {
						continue
					}
					if n := strings.Index(k[len(prefix):], "/"); delim != "" && n >= 0 {
						k = k[:len(prefix)+n+1]
					}
					if k > after && !slices.Contains(model, k) {
						model = append(model, k)
					}
				}
				for _, page := range []int{1, 2, 5, 1000} {
					var got []string
					for at := after; ; {
						l, err := cl.List(t.Context(), &meta.QList{Bucket: b.Name, Prefix: prefix, Delimiter: delim, After: at, Max: page})
						if err != nil {
							t.Fatal(err)
						}
						var p []string
						for _, o := range l.Objects {
							p = append(p, o.Path)
						}
						p = append(p, l.Prefixes...)
						slices.Sort(p)
						got = append(got, p...)
						if at = l.Next; at == "" {
							break
						}
					}
					if !slices.Equal(got, model) {
						t.Fatalf("prefix %q delimiter %q after %q by %d:\n got %q\nwant %q", prefix, delim, after, page, got, model)
					}
				}
			}
		}
	}
}

func TestLocksAcrossServers(t *testing.T) {
	c, cl, b := setup(t)
	ctx := t.Context()
	other := c.Client("b")
	i := put(t, cl, b, "f", []byte("x"))
	l := func(owner string, a, z uint64, ex bool) meta.Lock {
		return meta.Lock{Client: "c", Owner: owner, Start: a, End: z, Exclusive: ex}
	}
	want(t, cl.Lock(ctx, i.Ino, l("p", 0, 100, true)), meta.OK)
	want(t, other.Lock(ctx, i.Ino, l("p", 50, 60, false)), meta.Locked) // the same names, another server
	want(t, cl.Lock(ctx, i.Ino, l("q", 99, 101, false)), meta.Locked)
	want(t, other.Lock(ctx, i.Ino, l("p", 100, 200, true)), meta.OK)
	want(t, cl.Unlock(ctx, i.Ino, l("p", 40, 60, true)), meta.OK) // a hole in the middle
	want(t, other.Lock(ctx, i.Ino, l("p", 45, 50, true)), meta.OK)
	held, err := other.TestLock(ctx, i.Ino, l("p", 0, 10, false))
	if err != nil || held == nil || held.End != 40 {
		t.Fatalf("lock in the way: %+v %v", held, err)
	}
	cl.Close() // its locks go with its session
	want(t, other.Lock(ctx, i.Ino, l("z", 0, 40, true)), meta.OK)
	other.Close()
}

func TestSessionEndsOnce(t *testing.T) {
	c, cl, b := setup(t)
	put(t, cl, b, "f", nil)
	var id uint64
	c.State.View(func(v *meta.View) error { id = v.Sessions()[0].ID; return nil })
	c.Apply(meta.NewCommand("session-end", &meta.EndSession{ID: id}))
	put(t, cl, b, "g", nil) // refused at the first attempt, so it goes on in a new one
	// But one that may have been made isn't made again.
	c.State.View(func(v *meta.View) error { id = v.Sessions()[0].ID; return nil })
	c.Fail = func(what string) error {
		if what == "after:command:make" {
			c.Fail = nil
			c.Apply(meta.NewCommand("session-end", &meta.EndSession{ID: id}))
			return errors.New("the connection broke")
		}
		return nil
	}
	_, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "h", Kind: meta.File})
	var u *client.Unknown
	if !errors.As(err, &u) {
		t.Fatalf("got %v, want that it isn't known", err)
	}
}

func TestMultipart(t *testing.T) {
	_, cl, b := setup(t)
	ctx := t.Context()
	for _, sizes := range [][]int{{5 * cs, 5 * cs, 100}, {5*cs + 1, 3 * cs, 7}, {10}} {
		want(t, cl.StartUpload(ctx, &meta.StartUpload{ID: "u1", Bucket: b.Name, Path: "big"}), meta.OK)
		var all []byte
		for n, size := range sizes {
			data := random(size)
			x, err := cl.Build(ctx, b, bytes.NewReader(data), true)
			want(t, err, meta.OK)
			want(t, cl.PutPart(ctx, "u1", meta.Part{N: n + 1, Ino: x.Ino, Size: uint64(x.Size), ETag: x.ETag()}), meta.OK)
			all = append(all, data...)
		}
		u, err := cl.Upload(ctx, "u1", true)
		want(t, err, meta.OK)
		var inos []uint64
		for _, p := range u.Parts {
			inos = append(inos, p.Ino)
		}
		x, err := cl.Join(ctx, b, inos)
		want(t, err, meta.OK)
		i, err := cl.Put(ctx, &meta.PutObject{Bucket: b.Name, Path: "big", ETag: "x-3", Upload: "u1"}, x)
		want(t, err, meta.OK)
		if !bytes.Equal(content(t, cl, i), all) {
			t.Fatalf("parts of %v came back different", sizes)
		}
		_, err = cl.Upload(ctx, "u1", true)
		want(t, err, meta.NoEntry)
	}
}

// Uploads left half done don't keep removed files from being purged, though they
// come first and are kept for longer.
func TestPurgePassesUploads(t *testing.T) {
	c, cl, b := setup(t)
	now := time.Now()
	c.Now = func() time.Time { return now }
	for range 300 {
		if err := cl.Do(t.Context(), "build", &meta.Build{Bucket: b.Name}, nil); err != nil {
			t.Fatal(err)
		}
	}
	i := put(t, cl, b, "f", random(5))
	want(t, cl.RemoveObject(t.Context(), &meta.RemoveObject{Bucket: b.Name, Path: "f"}), meta.OK)
	due := func(after time.Duration, max int) (list []uint64) {
		if err := c.State.View(func(v *meta.View) error { list = v.ToPurge(now.Add(after).UnixNano(), max); return nil }); err != nil {
			t.Fatal(err)
		}
		return list
	}
	if l := due(59*time.Minute, 50); len(l) != 0 {
		t.Error("too early:", l)
	}
	if l := due(2*time.Hour, 50); len(l) != 1 || l[0] != i.Ino {
		t.Errorf("%v, not %d", l, i.Ino)
	}
	if l := due(25*time.Hour, 50); len(l) != 50 {
		t.Error(len(l), "at the end of all")
	}
}

// What is removed is purged when its time is up, and its chunks are condemned
// only when nothing uses them any more and never by a surplus rule that would
// leave too few.
func TestPurgeAndCondemn(t *testing.T) {
	c, cl, b := setup(t)
	now := time.Now()
	c.Now = func() time.Time { return now }
	data := random(3 * cs)
	i := put(t, cl, b, "f", data)
	put(t, cl, b, "keep", data[:cs])
	want(t, cl.RemoveObject(t.Context(), &meta.RemoveObject{Bucket: b.Name, Path: "f"}), meta.OK)
	purge := func() { c.Apply(meta.NewCommand("purge", &meta.Purge{Ino: i.Ino})) }
	purge()
	if !bytes.Equal(content(t, cl, i), data) {
		t.Fatal("purged too early")
	}
	now = now.Add(2 * time.Hour)
	purge()
	_, _, err := cl.ReadAt(t.Context(), i.Ino, make([]byte, 10), 0)
	want(t, err, meta.Stale)
	var chunks []*meta.Chunk
	view := func(fn func(v *meta.View)) {
		if err := c.State.View(func(v *meta.View) error { fn(v); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	unused := func() (n int) {
		view(func(v *meta.View) { chunks = v.Chunks(nil, 100) })
		for _, x := range chunks {
			if !x.Used() {
				n++
			}
		}
		return n
	}
	if unused() != 2 || len(chunks) != 3 {
		t.Fatalf("%d of %d chunks unused", unused(), len(chunks))
	}
	var hashes []meta.Hash
	for _, x := range chunks {
		hashes = append(hashes, x.Hash)
	}
	all := func() { c.Apply(meta.NewCommand("condemn-unused", &meta.CondemnUnused{Hashes: hashes})) }
	all()
	if unused() != 2 {
		t.Fatal("condemned too early")
	}
	put(t, cl, b, "again", data[cs:2*cs]) // one is wanted again
	now = now.Add(25 * time.Hour)
	all()
	if unused() != 0 || len(chunks) != 2 {
		t.Fatalf("%d chunks left, %d unused", len(chunks), unused())
	}
	// Its copies are condemned: a write that counted on them is refused, and
	// the client uploads it again.
	put(t, cl, b, "third", data[2*cs:])

	// Surplus: with two copies wanted and two there, none may go.
	x := chunks[0]
	for _, keep := range [][]meta.Stamp{{x.Copies[0].Stamp}, {x.Copies[0].Stamp, x.Copies[1].Stamp}, {{1}, {2}}, nil} {
		c.Apply(meta.NewCommand("condemn", &meta.Condemn{Items: []meta.CondemnItem{{Hash: x.Hash, Drop: x.Copies[1].Stamp, Keep: keep}}}))
	}
	view(func(v *meta.View) {
		if n, _ := v.Chunk(x.Hash); len(n.Copies) != 2 {
			t.Fatalf("%d copies left", len(n.Copies))
		}
	})
}

// A receipt from long ago, or for a copy since condemned, doesn't count.
func TestOldReceipts(t *testing.T) {
	c, cl, b := setup(t)
	now := time.Now()
	c.Now = func() time.Time { return now }
	i := put(t, cl, b, "f", nil)
	var h meta.Hash
	h[0] = 1
	rs := []meta.Receipt{{Hash: h, Copy: meta.Copy{Server: "s1", Stamp: meta.Stamp{1}}}, {Hash: h, Copy: meta.Copy{Server: "s2", Stamp: meta.Stamp{2}}}}
	try := func(ticket time.Time) error {
		return cl.Do(t.Context(), "patch", &meta.Patch{Ino: i.Ino, Receipts: rs, Ticket: ticket.UnixNano(),
			Swaps: []meta.Swap{{Idx: 0, New: h, Size: 5}}}, nil)
	}
	want(t, try(now.Add(-2*time.Hour)), meta.NeedChunks)
	c.Apply(meta.NewCommand("condemn-leftovers", &meta.CondemnLeftovers{Copies: rs[:1]}))
	want(t, try(now), meta.NeedChunks)
	rs[0].Copy.Stamp = meta.Stamp{3}
	rs[1].Copy.Server = "s1" // both on one machine
	want(t, try(now), meta.NeedChunks)
	rs[1].Copy.Server = "s2"
	want(t, try(now), meta.OK)
}

// Two masters given the same entries, in different batches, and one by way of a
// snapshot, end with the same bytes.
func TestSameStateEverywhere(t *testing.T) {
	c, cl, b := setup(t)
	for n := range 30 {
		put(t, cl, b, fmt.Sprintf("d%d/f%d", n%4, n), random(n*300))
		if n%3 == 0 {
			cl.RemoveObject(t.Context(), &meta.RemoveObject{Bucket: b.Name, Path: fmt.Sprintf("d%d/f%d", n%4, n)})
		}
	}
	at, sum, err := c.State.Digest()
	if err != nil {
		t.Fatal(err)
	}
	var snap bytes.Buffer
	if err := c.State.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s, err := meta.Open(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	broken := slices.Clone(snap.Bytes())
	broken[len(broken)/2] ^= 1
	if s.Restore(bytes.NewReader(broken)) == nil || s.Restore(bytes.NewReader(snap.Bytes()[:snap.Len()-40])) == nil {
		t.Fatal("took a damaged snapshot")
	}
	if err := s.Restore(bytes.NewReader(snap.Bytes())); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = meta.Open(dir, 0, nil); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if a, x, err := s.Digest(); err != nil || a != at || x != sum {
		t.Fatalf("restored %v %s, want %v %s (%v)", a, x, at, sum, err)
	}
}

// A long file read in order asks the master for where it is a few times, not
// for every read, and all of it is right. One read here and there fetches
// nothing it isn't asked for.
func TestReadLong(t *testing.T) {
	c, cl, b := setup(t)
	const chunks = 600
	data := random(chunks*cs + 77)
	i := put(t, cl, b, "long", data)
	x := c.remembering("x", 1000)
	defer x.Close()
	eventually(t, "that it remembers", func() bool { x.Inode(t.Context(), i.Ino); return x.Remembered(i.Ino) != nil })
	var queries, gets atomic.Int32
	c.Fail = func(what string) error {
		if what == "query:pieces" {
			queries.Add(1)
		} else if strings.HasPrefix(what, "get:") {
			gets.Add(1)
		}
		return nil
	}
	p := make([]byte, cs/2)
	for range 100 {
		off := rand.IntN(chunks * cs)
		if n, _, err := x.ReadAt(t.Context(), i.Ino, p, int64(off)); err != nil && err != io.EOF || n != min(len(p), len(data)-off) || !bytes.Equal(p[:n], data[off:off+n]) {
			t.Fatal("read here and there", err)
		}
	}
	if n := queries.Load(); n > 6 {
		t.Errorf("%d queries for 100 reads here and there", n)
	}
	if n := gets.Load(); n > 230 { // each can touch two chunks
		t.Errorf("%d chunks fetched for 100 reads here and there", n)
	}
	queries.Store(0)
	gets.Store(0)
	for off := 0; off < len(data); off += len(p) {
		n, _, err := x.ReadAt(t.Context(), i.Ino, p, int64(off))
		if err != nil && err != io.EOF || !bytes.Equal(p[:n], data[off:off+n]) || n != min(len(p), len(data)-off) {
			t.Fatal("read in order", off, n, err)
		}
	}
	if n := queries.Load(); n > 6 {
		t.Errorf("%d queries to read %d chunks in order", n, chunks)
	}
	if n := gets.Load(); n > chunks+1 {
		t.Errorf("%d chunks fetched to read %d in order", n, chunks)
	}
}
