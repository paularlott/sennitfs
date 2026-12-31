package meta

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// Files with several names, made, renamed, replaced and removed at random in a
// few folders, are what a simple list of names says they are. A master that
// applies the same in larger batches, dies on the way and starts again from what
// it had on its disk, and one that is given a copy, end with the same bytes.
func TestLinks(t *testing.T) {
	dir := t.TempDir()
	one, err := Open(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	two, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var log []mlog.Entry
	do := func(op string, body, into any) Code {
		t.Helper()
		e := entry(uint64(len(log)+1), op, body)
		log = append(log, e)
		res, err := one.Apply([]mlog.Entry{e})
		if err != nil {
			t.Fatal(op, err)
		}
		r := res[0].(*Reply)
		if r.Err != nil {
			return r.Err.Code
		}
		if into != nil {
			if err := Decode(r.Body, into); err != nil {
				t.Fatal(err)
			}
		}
		return OK
	}
	do("init", &Init{ChunkSize: 1 << 20}, nil)
	var b Bucket
	if c := do("bucket-create", &CreateBucket{Name: "bucket-b", Copies: 1}, &b); c != OK {
		t.Fatal(c)
	}
	type at struct {
		dir  uint64
		name string
	}
	dirs := []uint64{b.Root}
	for n := range 3 {
		var i Inode
		if c := do("make", &Make{Parent: b.Root, Name: fmt.Sprint("dir", n), Kind: Dir, Mode: 0755}, &i); c != OK {
			t.Fatal(c)
		}
		dirs = append(dirs, i.Ino)
	}
	names := map[at]uint64{}
	count := func(ino uint64) (n uint32) {
		for _, x := range names {
			if x == ino {
				n++
			}
		}
		return n
	}
	gone := map[uint64]bool{}
	some := func() at { return at{dirs[rand.IntN(len(dirs))], fmt.Sprint("n", rand.IntN(6))} }
	checked := func(got *Inode, p at, ino uint64) {
		t.Helper()
		if got.Ino != ino || got.Parent != p.dir || got.Name != p.name || got.Nlink() != count(ino) {
			t.Fatalf("%v is %+v, not %d with %d names", p, got, ino, count(ino))
		}
	}
	links := 0
	for n := range 3000 {
		p, q := some(), some()
		had, there := names[p]
		var i Inode
		was := OK
		switch rand.IntN(5) {
		case 0:
			kind := []Kind{File, File, Fifo, Socket, CharDev}[rand.IntN(5)]
			r := &Make{Parent: p.dir, Name: p.name, Kind: kind, Mode: 0644}
			if kind.Device() {
				r.Rdev = 1<<32 | 3
			}
			if was = do("make", r, &i); was == OK {
				names[p] = i.Ino
				checked(&i, p, i.Ino)
				if i.Rdev != r.Rdev {
					t.Fatalf("made %+v", i)
				}
			}
			if (was == Exists) != there || was != OK && was != Exists {
				t.Fatal("make: ", was)
			}
		case 1, 2:
			if !there {
				continue
			}
			_, taken := names[q]
			was = do("link", &Link{Ino: had, Parent: q.dir, Name: q.name}, &i)
			if was == OK {
				names[q] = had
				checked(&i, q, had)
				links++
			}
			if (was == Exists) != taken || was != OK && was != Exists {
				t.Fatal("link: ", was)
			}
		case 3:
			was = do("remove", &Remove{Parent: p.dir, Name: p.name}, nil)
			if (was == NoEntry) == there {
				t.Fatal("remove: ", was)
			}
			delete(names, p)
			if there && count(had) == 0 {
				gone[had] = true
			}
		case 4:
			to, over := names[q]
			was = do("rename", &Rename{FromParent: p.dir, FromName: p.name, ToParent: q.dir, ToName: q.name}, &i)
			if (was == NoEntry) == there {
				t.Fatal("rename: ", was)
			}
			if was != OK {
				continue
			}
			if !over || to != had { // of two names of one file both stay
				delete(names, p)
				names[q] = had
			}
			checked(&i, q, had)
			if over && count(to) == 0 {
				gone[to] = true
			}
		}
		if n%50 > 0 {
			continue
		}
		err := one.View(func(v *View) error {
			for _, bad := range v.Check() {
				t.Error(bad)
			}
			files := map[uint64]bool{}
			seen := map[at]uint64{}
			for p, ino := range names {
				files[ino] = true
				i, err := v.Lookup(p.dir, p.name)
				if err != nil {
					return err
				}
				checked(i, p, ino)
			}
			for _, d := range dirs {
				l, _, err := v.ReadDir(d, "", 1000)
				if err != nil {
					return err
				}
				for _, i := range l {
					if i.Kind == Dir {
						continue
					}
					seen[at{d, i.Name}] = i.Ino
					checked(i, at{d, i.Name}, i.Ino)
				}
			}
			if !maps.Equal(seen, names) {
				t.Errorf("listed %v, not %v", seen, names)
			}
			for ino := range gone {
				if i, err := v.Inode(ino); err == nil && i.Unlinked != Removed {
					t.Errorf("without a name: %+v", i)
				}
			}
			k, err := v.Bucket("bucket-b")
			if err != nil || int(k.Files) != len(files)+len(dirs)-1 {
				t.Errorf("%d files are counted, there are %d (%v)", k.Files, len(files)+len(dirs)-1, err)
			}
			return nil
		})
		if err != nil || t.Failed() {
			t.Fatal(n, err)
		}
	}
	if links < 100 || len(gone) < 100 {
		t.Fatalf("only %d links and %d files gone", links, len(gone))
	}

	apply := func(s *State, to int) {
		t.Helper()
		for from := int(s.Applied().Index); from < to; {
			n := min(from+1+rand.IntN(40), to)
			if _, err := s.Apply(log[from:n]); err != nil {
				t.Fatal(err)
			}
			from = n
		}
	}
	_, want, err := one.Digest()
	if err != nil {
		t.Fatal(err)
	}
	same := func(s *State, who string) {
		t.Helper()
		if _, got, err := s.Digest(); err != nil || got != want {
			t.Fatalf("%s has something else (%v)", who, err)
		}
	}
	apply(two, len(log)/2)
	if err := two.Sync(); err != nil {
		t.Fatal(err)
	}
	apply(two, len(log)*3/4)
	left := t.TempDir()
	if err := two.db.Checkpoint(left + "/state-1"); err != nil {
		t.Fatal(err)
	}
	apply(two, len(log))
	same(two, "one with other batches")
	var snap bytes.Buffer
	if err := two.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	two.Close()
	again, err := Open(left, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if n := int(again.Applied().Index); n >= len(log)*3/4 {
		t.Fatalf("nothing was lost: at %d", n)
	}
	apply(again, len(log))
	same(again, "one that crashed")
	copied, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	if err := copied.Restore(&snap); err != nil {
		t.Fatal(err)
	}
	same(copied, "a copy")
}

func TestLinkRefused(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := uint64(0)
	do := func(op string, body, into any) Code {
		t.Helper()
		n++
		res, err := s.Apply([]mlog.Entry{entry(n, op, body)})
		if err != nil {
			t.Fatal(err)
		}
		if r := res[0].(*Reply); r.Err != nil {
			return r.Err.Code
		} else if into != nil {
			if err := Decode(r.Body, into); err != nil {
				t.Fatal(err)
			}
		}
		return OK
	}
	do("init", &Init{ChunkSize: 1 << 20}, nil)
	var a, b Bucket
	do("bucket-create", &CreateBucket{Name: "bucket-a", Copies: 1}, &a)
	do("bucket-create", &CreateBucket{Name: "bucket-b", Copies: 1}, &b)
	var f, d, gone, sym Inode
	do("make", &Make{Parent: a.Root, Name: "f", Kind: File}, &f)
	do("make", &Make{Parent: a.Root, Name: "d", Kind: Dir}, &d)
	do("make", &Make{Parent: a.Root, Name: "gone", Kind: File}, &gone)
	do("make", &Make{Parent: a.Root, Name: "sym", Kind: Symlink, Target: "x"}, &sym)
	do("remove", &Remove{Parent: a.Root, Name: "gone"}, nil)
	for _, c := range []struct {
		what   string
		ino    uint64
		parent uint64
		name   string
		want   Code
	}{
		{"a folder", d.Ino, a.Root, "x", IsDir},
		{"a bucket", a.Root, a.Root, "x", IsDir},
		{"a removed file", gone.Ino, a.Root, "x", NoEntry},
		{"nothing", 12345, a.Root, "x", Stale},
		{"into another bucket", f.Ino, b.Root, "x", CrossBucket},
		{"into a file", f.Ino, f.Ino, "x", NotDir},
		{"a name there is", f.Ino, a.Root, "d", Exists},
		{"its own name", f.Ino, a.Root, "f", Exists},
		{"no name", f.Ino, a.Root, "..", Invalid},
		{"a symbolic link", sym.Ino, d.Ino, "x", OK},
	} {
		if got := do("link", &Link{Ino: c.ino, Parent: c.parent, Name: c.name}, nil); got != c.want {
			t.Errorf("%s: %q, not %q", c.what, got, c.want)
		}
	}
	for _, r := range []*Make{
		{Kind: BlockDev + 1}, {Kind: File, Rdev: 1}, {Kind: Fifo, Rdev: 1},
	} {
		r.Parent, r.Name = a.Root, "bad"
		if got := do("make", r, nil); got != Invalid {
			t.Errorf("made %+v: %q", r, got)
		}
	}
	// Two names replaced and removed within one entry: the last of them goes with
	// the inode, however the entry got there.
	for _, name := range []string{"p", "q", "r"} {
		if c := do("link", &Link{Ino: f.Ino, Parent: d.Ino, Name: name}, nil); c != OK {
			t.Fatal(c)
		}
	}
	var got []string
	s.View(func(v *View) error {
		i, _ := v.Inode(f.Ino)
		t := &tx{b: v.t.b, dirty: map[string][]byte{}}
		for i.Links > 0 { // as an entry would that takes one after the other
			got = append(got, i.Name)
			t.dropLink(i, i.Parent, i.Name)
		}
		got = append(got, i.Name)
		return nil
	})
	if !slices.Equal(got, []string{"f", "p", "q", "r"}) {
		t.Errorf("its names went in this order: %q", got)
	}
	s.View(func(v *View) error {
		for _, bad := range v.Check() {
			t.Error(bad)
		}
		return nil
	})
}
