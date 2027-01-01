package send_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"path"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/clienttest"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/send"
)

type side struct {
	*testing.T
	c     *clienttest.Cluster
	s     *client.Client
	fails atomic.Int64 // how many patches and puts go well before all fail, 0 for no end
	clock int64
}

func newSide(t *testing.T, chunk uint32) *side {
	c, err := clienttest.New(t.TempDir(), 2, chunk)
	if err != nil {
		t.Fatal(err)
	}
	x := &side{T: t, c: c, clock: 1000}
	c.Fail = func(what string) error {
		if x.fails.Load() > 0 && (what == "command:put-object" || what == "command:patch" || what == "command:make" || what == "command:remove") && x.fails.Add(-1) <= 0 {
			x.fails.Store(1)
			return &meta.Error{Code: meta.Internal, Text: "made to fail"}
		}
		return nil
	}
	x.s = c.Client("one")
	t.Cleanup(func() {
		x.fails.Store(0)
		if p := c.Check(); len(p) > 0 {
			t.Error(p)
		}
		x.s.Close()
		c.Close()
	})
	if _, err := x.s.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 2}); err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *side) must(err error) {
	x.Helper()
	if err != nil {
		x.Fatal(err)
	}
}

func (x *side) at(p string) *meta.Inode {
	b, err := x.s.Bucket(x.Context(), "demo")
	x.must(err)
	i, err := x.s.Inode(x.Context(), b.Root)
	for n := range strings.SplitSeq(p, "/") {
		if n != "" && n != "." && err == nil {
			if i, err = x.s.Lookup(x.Context(), i.Ino, n); meta.CodeOf(err) == meta.NoEntry {
				return nil
			}
		}
	}
	x.must(err)
	return i
}

func (x *side) make(p string, k meta.Kind, target string) *meta.Inode {
	x.clock++
	i, err := x.s.Make(x.Context(), &meta.Make{Parent: x.at(path.Dir(p)).Ino, Name: path.Base(p), Kind: k, Mode: 0600 + uint32(x.clock%64), UID: uint32(x.clock % 7), Target: target})
	x.must(err)
	return i
}

func (x *side) write(ino uint64, off int64, content []byte) {
	x.clock++
	_, err := x.s.WriteAt(x.Context(), ino, []client.Span{{Off: off, Data: content}}, x.clock)
	x.must(err)
}

// all is everything in a folder, but for the time of the folder itself.
func (x *side) all(p string) map[string]string {
	m := map[string]string{}
	var walk func(dir uint64, base string)
	walk = func(dir uint64, base string) {
		l, err := x.s.ReadDir(x.Context(), dir, "", 10000)
		x.must(err)
		for _, i := range l.List {
			s := fmt.Sprint(i.Kind, i.Mode, i.UID, i.GID, i.Size, i.Mtime, i.Target)
			if i.Kind == meta.File {
				r := x.s.Reader(x.Context(), i, 0, int64(i.Size))
				b, err := io.ReadAll(r)
				x.must(err)
				r.Close()
				s += fmt.Sprint(bytes.Count(b, []byte{0}), " ", string(b[:min(20, len(b))]), clienttestSum(b))
			}
			m[base+i.Name] = s
			if i.Kind == meta.Dir {
				walk(i.Ino, base+i.Name+"/")
			}
		}
	}
	walk(x.at(p).Ino, "")
	return m
}

func clienttestSum(b []byte) (n uint64) {
	for _, c := range b {
		n = n*1099511628211 + uint64(c) + 1
	}
	return n
}

func same(t *testing.T, a, b map[string]string) {
	t.Helper()
	if maps.Equal(a, b) {
		return
	}
	for k, v := range a {
		if b[k] != v {
			t.Errorf("%s: %q sent, %q there", k, v, b[k])
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			t.Errorf("%s is there", k)
		}
	}
	t.FailNow()
}

func TestSend(t *testing.T) {
	a, b := newSide(t, 4096), newSide(t, 16384)
	a.make("d", meta.Dir, "")
	a.make("d/x", meta.Dir, "")
	a.write(a.make("d/x/f", meta.File, "").Ino, 0, []byte("hello"))
	a.make("d/link", meta.Symlink, "x/f")
	for n := range 1200 { // more than one answer has
		a.make(fmt.Sprintf("d/x/n%d", n), meta.File, "")
	}
	large := bytes.Repeat([]byte("0123456789abcdef"), 10<<20/16)
	big := a.make("d/big", meta.File, "").Ino
	a.write(big, 0, large)
	a.make("not", meta.File, "")
	ctx := t.Context()
	r, err := send.Send(ctx, a.s, b.s, "demo/d", "demo/to/here", send.Options{})
	a.must(err)
	if !r.Whole || r.Files != 1202 || r.Folders != 1 {
		t.Errorf("%+v", r)
	}
	same(t, a.all("d"), b.all("to/here"))

	r, err = send.Send(ctx, a.s, b.s, "demo/d", "demo/to/here", send.Options{})
	a.must(err)
	if r.Whole || r.Files+r.Folders+r.Changed+r.Same != 0 {
		t.Errorf("with nothing to send: %+v", r)
	}
	a.write(big, 5000, []byte("changed"))
	a.write(a.at("d/x/f").Ino, 5, []byte(" you"))
	a.must(a.s.Remove(ctx, a.at("d/x").Ino, "n7", false))
	r, err = send.Send(ctx, a.s, b.s, "demo/d", "demo/to/here", send.Options{})
	a.must(err)
	if r.Whole || r.Files != 1 || r.Changed != 1 || r.Deleted != 1 || r.Bytes > 5000 {
		t.Errorf("after small changes: %+v", r)
	}
	same(t, a.all("d"), b.all("to/here"))
	if l, _ := a.s.Snapshots(ctx, "demo"); len(l) != 1 {
		t.Errorf("%d snapshots are left", len(l))
	}

	// What is there and wasn't sent stays unless it is said.
	b.make("other", meta.Dir, "")
	b.make("other/mine", meta.File, "")
	if _, err := send.Send(ctx, a.s, b.s, "demo/d", "demo/other", send.Options{}); err == nil || b.at("other/mine") == nil {
		t.Error("it was replaced")
	}
	if _, err := send.Send(ctx, a.s, b.s, "demo", "demo/to/here", send.Options{}); err == nil {
		t.Error("another source")
	}
	_, err = send.Send(ctx, a.s, b.s, "demo/d", "demo/other", send.Options{Replace: true, Keep: 1 << 40})
	a.must(err)
	same(t, a.all("d"), b.all("other"))
	if l, _ := b.s.Snapshots(ctx, "demo"); len(l) != 1 || l[0].Until == 0 {
		t.Errorf("at the other end: %+v", l)
	}
}

// With another owner all there has that one, also when it is only asked for later,
// and when that run is cut off.
func TestSendOwner(t *testing.T) {
	a, b := newSide(t, 4096), newSide(t, 65536)
	a.make("d", meta.Dir, "")
	a.make("d/x", meta.Dir, "")
	a.make("d/x/link", meta.Symlink, "f")
	for n := range 60 {
		a.write(a.make(fmt.Sprintf("d/x/f%d", n), meta.File, "").Ino, 0, []byte("hello"))
	}
	uid, gid := uint32(33), uint32(34)
	with := send.Options{UID: &uid, GID: &gid}
	run := func(o send.Options) (*send.Result, error) {
		return send.Send(t.Context(), a.s, b.s, "demo/d", "demo/to", o)
	}
	owned := func(what string, u, g *uint32) {
		t.Helper()
		var walk func(from, to string)
		walk = func(from, to string) {
			x, y := a.at(from), b.at(to)
			wu, wg := x.UID, x.GID
			if u != nil {
				wu = *u
			}
			if g != nil {
				wg = *g
			}
			if y == nil || y.UID != wu || y.GID != wg || y.Mode != x.Mode {
				t.Fatalf("%s: %s is %+v, not of %d:%d", what, to, y, wu, wg)
			}
			if x.Kind == meta.Dir {
				l, err := a.s.ReadDir(t.Context(), x.Ino, "", 1000)
				a.must(err)
				for _, i := range l.List {
					walk(from+"/"+i.Name, to+"/"+i.Name)
				}
			}
		}
		walk("d", "to")
	}
	_, err := run(send.Options{})
	a.must(err)
	owned("as in the source", nil, nil)
	b.fails.Store(0)
	n := atomic.Int64{}
	was := b.c.Fail
	b.c.Fail = func(what string) error {
		if what == "command:setattr" && n.Add(1) == 20 {
			return &meta.Error{Code: meta.Internal, Text: "made to fail"}
		}
		return was(what)
	}
	if _, err := run(with); err == nil {
		t.Error("it wasn't cut off")
	}
	r, err := run(with)
	a.must(err)
	owned("asked for later", &uid, &gid)
	if r.Files > 0 || r.Bytes > 0 {
		t.Errorf("content was sent again: %+v", r)
	}
	a.write(a.make("d/new", meta.File, "").Ino, 0, []byte("new"))
	a.write(a.at("d/x/f3").Ino, 0, []byte("changed"))
	r, err = run(with)
	a.must(err)
	if r.Whole || r.Files != 2 {
		t.Errorf("after a change: %+v", r)
	}
	owned("after a change", &uid, &gid)
	_, err = run(send.Options{GID: &gid})
	a.must(err)
	owned("only the group", nil, &gid)
	_, err = run(send.Options{})
	a.must(err)
	owned("as in the source again", nil, nil)
	same(t, a.all("d"), b.all("to"))
}

// What the other side has already isn't sent to it, however it came there. Only
// chunks of up to 64 KB are, as sending one is no slower than asking.
func TestSendsOnlyMissingChunks(t *testing.T) {
	const cs, n = 128 << 10, 20
	a, b := newSide(t, cs), newSide(t, cs)
	content := make([]byte, n*cs)
	rand.NewChaCha8([32]byte{1}).Read(content)
	a.make("d", meta.Dir, "")
	a.write(a.make("d/f", meta.File, "").Ino, 0, content)
	var puts atomic.Int64
	b.c.Fail = func(what string) error {
		if strings.HasPrefix(what, "put:") {
			puts.Add(1)
		}
		return nil
	}
	sent := func(what, to string, want int64) {
		t.Helper()
		puts.Store(0)
		_, err := send.Send(t.Context(), a.s, b.s, "demo/d", "demo/"+to, send.Options{})
		a.must(err)
		if p := puts.Load(); p != want*2 { // two copies
			t.Errorf("%s: %d chunks were put there, not %d", what, p, want*2)
		}
		same(t, a.all("d"), b.all(to))
	}
	sent("nothing is there", "x", n)
	sent("nothing changed", "x", 0)
	a.write(a.make("d/again", meta.File, "").Ino, 0, content)
	sent("a copy of a file under another name", "x", 0)
	a.must(a.s.Remove(t.Context(), a.at("d").Ino, "again", false))
	a.write(a.at("d/f").Ino, 5*cs+7, []byte("changed"))
	sent("a file of less than 8 MB changed in one place", "x", 1)
	sent("all of it to an empty folder", "y", 0)
}

// Whatever is changed, and wherever sending is cut off, in the end all is there.
func TestSendModel(t *testing.T) {
	for seed := range uint64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			a, b := newSide(t, 4096), newSide(t, 4096)
			r := rand.New(rand.NewPCG(seed, 9))
			names := []string{"a", "b", "c", "d"}
			var dirs func(p string) []string
			dirs = func(p string) []string {
				out := []string{p}
				l, err := a.s.ReadDir(t.Context(), a.at(p).Ino, "", 100)
				a.must(err)
				for _, i := range l.List {
					if i.Kind == meta.Dir {
						out = append(out, dirs(path.Join(p, i.Name))...)
					}
				}
				return out
			}
			cut := 0
			for range 25 {
				for range r.IntN(12) {
					l := dirs("")
					d, name := l[r.IntN(len(l))], names[r.IntN(4)]
					p := path.Join(d, name)
					i := a.at(p)
					switch n := r.IntN(10); {
					case i == nil && n < 4:
						a.make(p, meta.Dir, "")
					case i == nil && n < 5:
						a.make(p, meta.Symlink, fmt.Sprint(n, a.clock))
					case i == nil:
						f := a.make(p, meta.File, "")
						size := 10 + r.IntN(9000)
						if r.IntN(15) == 0 {
							size = 9 << 20
						}
						a.write(f.Ino, 0, bytes.Repeat([]byte{byte('a' + r.IntN(20))}, size))
					case n < 3 && i.Kind == meta.Dir:
						to := l[r.IntN(len(l))]
						a.s.Rename(t.Context(), &meta.Rename{FromParent: a.at(d).Ino, FromName: name, ToParent: a.at(to).Ino, ToName: names[r.IntN(4)]})
					case n < 5 && i.Kind != meta.Dir:
						a.must(a.s.Remove(t.Context(), a.at(d).Ino, name, false))
					case n < 6:
						a.clock++
						_, err := a.s.SetAttr(t.Context(), &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Mtime: &a.clock}})
						a.must(err)
					case n < 7 && i.Kind == meta.File:
						a.clock++
						_, err := a.s.Truncate(t.Context(), i.Ino, int64(r.IntN(9000)), a.clock)
						a.must(err)
					case i.Kind == meta.File:
						a.write(i.Ino, int64(r.IntN(int(i.Size)+5000)), []byte("some more"))
					}
				}
				b.fails.Store(int64(r.IntN(25)))
				_, err := send.Send(t.Context(), a.s, b.s, "demo", "demo/copy", send.Options{})
				b.fails.Store(0)
				if err != nil {
					cut++
					if !strings.Contains(err.Error(), "made to fail") && !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
					continue
				}
				same(t, a.all(""), b.all("copy"))
			}
			_, err := send.Send(t.Context(), a.s, b.s, "demo", "demo/copy", send.Options{})
			a.must(err)
			same(t, a.all(""), b.all("copy"))
			if cut == 0 {
				t.Error("none was cut off")
			}
		})
	}
}
