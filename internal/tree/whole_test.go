package tree_test

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/tree"
)

// A folder copied as one has all of the other, whatever order it is filled in,
// and it takes one change however much there is.
func TestWhole(t *testing.T) {
	r := setup(t, 2, 2)
	r.make("demo/src", meta.Dir, "")
	r.make("demo/src/empty", meta.Dir, "")
	r.make("demo/src/big", meta.File, strings.Repeat("0123456789abcdef", 2500*4096/16)+"end") // takes three goes
	r.make("demo/src/after", meta.File, "after it")
	r.make("demo/src/link", meta.Symlink, "../x")
	r.make("demo/src/d", meta.Dir, "")
	r.make("demo/src/d/deep", meta.Dir, "")
	r.make("demo/src/d/deep/er", meta.File, "y")
	for n := range 450 { // more than one go
		r.make(fmt.Sprintf("demo/src/d/f%d", n), meta.File, fmt.Sprint(n))
	}
	_, err := r.s.Link(t.Context(), r.at("demo/src/after").Ino, r.at("demo/src/d").Ino, "other")
	r.must(err)
	for n, p := range []string{"d/f1", "link", "big", "empty", "d", ""} {
		r.time(path.Join("demo/src", p), int64(1000+n))
	}
	want := r.all("demo/src")
	asked := map[string]int{}
	r.fail(func(what string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		asked[what]++
		return nil
	})
	for n := range 4 {
		if res := r.cp("demo/src", fmt.Sprint("demo/c", n), tree.Options{}); !res.Whole {
			t.Error("not as a whole")
		}
	}
	if asked["command:clone"] != 4 || asked["command:copy"]+asked["own:fill"] > 0 {
		t.Error("it took", asked)
	}
	r.fail(nil)
	if err := r.s.Do(t.Context(), "clone", &meta.Clone{From: r.at("demo/src/d").Ino, Ino: r.at("demo/c0").Ino}, nil); meta.CodeOf(err) != meta.NotEmpty {
		t.Error("cloned over one that is only not filled yet:", err)
	}
	uid := uint32(33)
	r.cp("demo/c3", "demo/c4", tree.Options{UID: &uid}) // of one that has nothing yet
	if p := r.c.Check(); len(p) > 0 {
		t.Fatal(p)
	}
	r.same(r.all("demo/c1"), want) // on demand
	r.c.FillAll(2)                 // some
	if p := r.c.Check(); len(p) > 0 {
		t.Fatal(p)
	}
	r.same(r.all("demo/c2"), want)
	if more, err := r.c.FillAll(1000); more || err != nil {
		t.Fatal(more, err)
	}
	r.same(r.all("demo/c0"), want)
	r.same(r.all("demo/c3"), want)
	r.same(r.all("demo/src"), want)
	for k, v := range want {
		f := strings.SplitN(v, " ", 4)
		want[k] = f[0] + " " + f[1] + " 33:" + strings.Split(f[2], ":")[1] + " " + f[3]
	}
	r.same(r.all("demo/c4"), want)
	files := map[string]int64{}
	r.must(r.c.State.View(func(v *meta.View) error {
		b, err := v.Bucket("demo")
		files["n"], files["bytes"] = b.Files, b.Bytes
		return err
	}))
	one := int64(len(want))
	if files["n"] != 6*one-1 { // a second name in the source is no other file
		t.Errorf("%v are counted, not 6 times %d less 1", files, one)
	}
}

// node is a file or folder of the model.
type node struct {
	content string
	mode    uint32
	in      map[string]*node // nil for a file
}

func (n *node) copy() *node {
	c := *n
	if n.in != nil {
		c.in = map[string]*node{}
		for k, x := range n.in {
			c.in[k] = x.copy()
		}
	}
	return &c
}

func (n *node) all(at string, out map[string]string) {
	out[at] = fmt.Sprintf("%v %o %s", n.in != nil, n.mode, n.content)
	for k, x := range n.in {
		x.all(path.Join(at, k), out)
	}
}

func (n *node) folders(at string, l []string) []string {
	if n.in == nil {
		return l
	}
	l = append(l, at)
	for _, k := range slices.Sorted(maps.Keys(n.in)) {
		l = n.in[k].folders(path.Join(at, k), l)
	}
	return l
}

func (n *node) at(p string) *node {
	for name := range strings.SplitSeq(p, "/") {
		if name != "" {
			n = n.in[name]
		}
	}
	return n
}

// Folders are cloned, and clones of those that have nothing yet, while things in
// all of them are made, changed, moved and removed by two clients, some of whose
// requests and answers get lost, and some folders are filled in between. All is
// as if each was copied at once.
func TestWholeRandom(t *testing.T) {
	for seed := range uint64(24) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := setup(t, 1, 1)
			other := r.c.Client("other")
			defer other.Close()
			first := r.s
			rnd, lost := rand.New(rand.NewPCG(9, seed)), rand.New(rand.NewPCG(8, seed))
			root := &node{in: map[string]*node{}, mode: r.at("demo").Mode}
			if seed%2 == 0 {
				r.fail(func(what string) error {
					r.mu.Lock()
					defer r.mu.Unlock()
					if !strings.HasPrefix(what, "own:") && lost.IntN(12) == 0 {
						return errors.New("lost")
					}
					return nil
				})
			}
			names := []string{"a", "b", "c", "d", "e"}
			clones := 0
			for step := range 220 {
				r.s = first
				if rnd.IntN(2) == 0 {
					r.s = other
				}
				dirs := root.folders("", nil)
				dir, name := dirs[rnd.IntN(len(dirs))], names[rnd.IntN(len(names))]
				d := root.at(dir)
				x := d.in[name]
				p := path.Join("demo", dir)
				ino := r.at(p).Ino
				mode := uint32(0600 + rnd.IntN(64))
				if !strings.Contains(dir, "/") && rnd.IntN(3) == 0 || step < 25 {
					switch { // so that there is much to copy
					case x == nil && strings.Count(dir, "/") < 3 && rnd.IntN(2) == 0:
						_, err := r.s.Make(t.Context(), &meta.Make{Parent: ino, Name: name, Kind: meta.Dir, Mode: mode})
						r.must(err)
						d.in[name] = &node{mode: mode, in: map[string]*node{}}
					case x == nil:
						i, err := r.s.Make(t.Context(), &meta.Make{Parent: ino, Name: name, Kind: meta.File, Mode: mode})
						r.must(err)
						r.write(i.Ino, fmt.Sprint(step))
						d.in[name] = &node{mode: mode, content: fmt.Sprint(step)}
					}
					continue
				}
				switch k := rnd.IntN(20); {
				case k < 7: // clone
					from := dirs[rnd.IntN(len(dirs))]
					to := path.Join(dir, name)
					if x != nil && (x.in == nil || len(x.in) > 0) || from == "" || strings.HasPrefix(to+"/", from+"/") || strings.HasPrefix(from+"/", to+"/") || len(root.at(from).folders("", nil)) > 40 || strings.Count(to, "/") > 5 {
						continue
					}
					if res := r.cp(path.Join("demo", from), path.Join("demo", to), tree.Options{}); !res.Whole {
						t.Fatal("not as a whole")
					}
					d.in[name] = root.at(from).copy()
					clones++
				case x == nil:
				case k < 10 && x.in == nil:
					i, err := r.s.Lookup(t.Context(), ino, name)
					r.must(err)
					c := fmt.Sprint(step)
					r.write(i.Ino, c)
					if len(c) < len(x.content) {
						c += x.content[len(c):]
					}
					x.content = c
				case k < 12:
					i, err := r.s.Lookup(t.Context(), ino, name)
					r.must(err)
					_, err = r.s.SetAttr(t.Context(), &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Mode: &mode}})
					r.must(err)
					x.mode = mode
				case k < 14:
					err := r.s.Remove(t.Context(), ino, name, x.in != nil)
					if len(x.in) > 0 {
						if meta.CodeOf(err) != meta.NotEmpty {
							t.Fatal("removed a folder with something in it:", err)
						}
						continue
					}
					r.must(err)
					delete(d.in, name)
				case k < 18: // move, over what is there if that can be
					to, as := dirs[rnd.IntN(len(dirs))], names[rnd.IntN(len(names))]
					old := root.at(to).in[as]
					if x == old || x.in != nil && strings.HasPrefix(to+"/", path.Join(dir, name)+"/") || old != nil && ((old.in == nil) != (x.in == nil) || len(old.in) > 0) {
						continue
					}
					_, err := r.s.Rename(t.Context(), &meta.Rename{FromParent: ino, FromName: name, ToParent: r.at(path.Join("demo", to)).Ino, ToName: as})
					r.must(err)
					delete(d.in, name)
					root.at(to).in[as] = x
				case k < 19:
					_, err := r.c.FillAll(1 + rnd.IntN(3))
					r.must(err)
				default:
					at := path.Join(dir, name)
					got, want := map[string]string{}, map[string]string{}
					root.at(at).all("", want)
					for k, v := range r.all(path.Join("demo", at)) {
						f := strings.SplitN(v, " ", 5)
						got[k] = fmt.Sprintf("%v %s %s", f[0] == "2", f[1], f[4][strings.Index(f[4], " ")+1:])
					}
					r.same(got, want)
				}
				if p := r.c.Check(); len(p) > 0 {
					t.Fatal("after step", step, p)
				}
				if t.Failed() {
					t.Fatal("at step", step)
				}
			}
			r.fail(nil)
			want := map[string]string{}
			root.all("", want)
			look := func() {
				t.Helper()
				got := map[string]string{}
				for k, v := range r.all("demo") {
					f := strings.SplitN(v, " ", 5)
					got[k] = fmt.Sprintf("%v %s %s", f[0] == "2", f[1], f[4][strings.Index(f[4], " ")+1:])
				}
				r.same(got, want)
			}
			look()
			if more, err := r.c.FillAll(100000); more || err != nil {
				t.Fatal(more, err)
			}
			r.s = r.c.Client("fresh")
			defer r.s.Close()
			look()
			if clones < 5 {
				t.Error("only clones:", clones)
			}
		})
	}
}

// A file is changed by a name it has elsewhere, or loses it.
func TestWholeLinked(t *testing.T) {
	r := setup(t, 1, 1)
	r.make("demo/s", meta.Dir, "")
	r.make("demo/s/d", meta.Dir, "")
	r.make("demo/other", meta.Dir, "")
	for _, n := range []string{"a", "b"} { // its first name is in one or the other
		f, second := "demo/s/d/"+n, r.at("demo/other").Ino
		if n == "b" {
			f, second = "demo/other/"+n, r.at("demo/s/d").Ino
		}
		_, err := r.s.Link(t.Context(), r.make(f, meta.File, "before").Ino, second, n)
		r.must(err)
	}
	want := r.all("demo/s")
	for n, name := range []string{"a", "b", "a", "b"} {
		to := fmt.Sprint("demo/c", n)
		if n == 2 {
			want = r.all("demo/s")
		}
		r.cp("demo/s", to, tree.Options{})
		if n < 2 {
			r.write(r.at("demo/other/"+name).Ino, "after!")
			want2 := r.all("demo/s")
			r.same(r.all(to), want)
			want = want2
		} else {
			r.must(r.s.Remove(t.Context(), r.at("demo/other").Ino, name, false))
			r.same(r.all(to), want)
		}
	}
}

// Listing by path, as S3 does, goes through folders not filled yet as through any.
func TestWholeListed(t *testing.T) {
	r := setup(t, 1, 1)
	r.make("demo/s", meta.Dir, "")
	for d := range 30 {
		r.make(fmt.Sprintf("demo/s/%d", d), meta.Dir, "")
		for f := range 12 {
			r.make(fmt.Sprintf("demo/s/%d/%d", d, f), meta.File, fmt.Sprint(d, f))
		}
	}
	list := func(in string) (l []string) {
		q := &meta.QList{Bucket: "demo", Prefix: in + "/", Max: 50}
		for {
			got, err := r.s.List(t.Context(), q)
			r.must(err)
			for _, o := range got.Objects {
				l = append(l, strings.TrimPrefix(o.Path, in))
			}
			if q.After = got.Next; q.After == "" {
				return l
			}
		}
	}
	r.cp("demo/s", "demo/c", tree.Options{})
	want, got := list("s"), list("c")
	if len(want) != 360+31 || !slices.Equal(got, want) {
		t.Errorf("%d are listed, not the %d of the source", len(got), len(want))
	}
}

// A copy keeps the owner and group of everything in it, and either or both can be
// forced on all of it, copied as one or one by one.
func TestOwners(t *testing.T) {
	r := setup(t, 1, 1)
	r.make("demo/src", meta.Dir, "")
	r.make("demo/src/f", meta.File, "x")
	r.make("demo/src/link", meta.Symlink, "f")
	r.make("demo/src/d", meta.Dir, "")
	r.make("demo/src/d/deep", meta.Dir, "")
	r.make("demo/src/d/deep/er", meta.File, "y")
	src, id, root := r.all("demo/src"), uint32(33), uint32(0)
	n := 0
	for _, o := range []tree.Options{{}, {UID: &id}, {GID: &id}, {UID: &id, GID: &id}, {UID: &root, GID: &root}} {
		for _, whole := range []bool{true, false} {
			if !whole {
				o.Say = byEach.Say
			}
			want := map[string]string{}
			for k, v := range src {
				f := strings.SplitN(v, " ", 4)
				uid, gid, _ := strings.Cut(f[2], ":")
				if o.UID != nil {
					uid = fmt.Sprint(*o.UID)
				}
				if o.GID != nil {
					gid = fmt.Sprint(*o.GID)
				}
				want[k] = f[0] + " " + f[1] + " " + uid + ":" + gid + " " + f[3]
			}
			n++
			to := fmt.Sprint("demo/c", n)
			if res := r.cp("demo/src", to, o); res.Whole != whole {
				t.Errorf("as a whole: %v, not %v", res.Whole, whole)
			}
			r.same(r.all(to), want)
		}
	}
	r.same(r.all("demo/src"), src)
}
