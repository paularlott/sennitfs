package meta

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// A file gets the time of change that a mount has shown it to have, but not before
// all masters know of that. Each change gives it a later one than before.
func TestShown(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := uint64(0)
	do := func(op string, body, into any) {
		t.Helper()
		n++
		res, err := s.Apply([]mlog.Entry{entry(n, op, body)})
		if err != nil {
			t.Fatal(err)
		}
		r := res[0].(*Reply)
		if r.Err != nil {
			t.Fatal(op, r.Err)
		}
		if into != nil {
			if err := Decode(r.Body, into); err != nil {
				t.Fatal(err)
			}
		}
	}
	ahead, mode := int64(1)<<40, uint32(0600) // the log's time is a few ns
	var b Bucket
	do("init", &Init{ChunkSize: 1 << 20}, nil)
	do("level", &SetLevel{shownLevel - 1}, nil)
	do("bucket-create", &CreateBucket{Name: "files", Copies: 1}, &b)
	var old, f, d, x Inode
	do("make", &Make{Parent: b.Root, Name: "old", Kind: File, Shown: ahead}, &old)
	if old.Ctime >= ahead {
		t.Error("the version before doesn't do that")
	}
	do("level", &SetLevel{shownLevel}, nil)
	is := func(i *Inode, want int64) {
		t.Helper()
		if i.Ctime != want {
			t.Errorf("changed at %d and not %d", i.Ctime, want)
		}
	}
	do("make", &Make{Parent: b.Root, Name: "f", Kind: File, Shown: ahead}, &f)
	is(&f, ahead)
	do("make", &Make{Parent: b.Root, Name: "d", Kind: Dir, Shown: ahead}, &d)
	is(&d, ahead)
	set := func(shown int64) {
		t.Helper()
		x = Inode{}
		do("setattr", &SetAttr{Ino: f.Ino, Attrs: Attrs{Mode: &mode}, Shown: shown}, &x)
	}
	set(ahead + 10)
	is(&x, ahead+10)
	set(ahead + 10) // the next part of the same change
	is(&x, ahead+10)
	set(ahead + 5) // by a clock that is behind
	is(&x, ahead+11)
	set(0) // by the master's, which is too
	is(&x, ahead+12)
	var p Patched
	do("patch", &Patch{Ino: f.Ino, GrowTo: 10, Mtime: 5, Shown: ahead + 20}, &p)
	is(&p.Inode, ahead+20)
	if p.Inode.Mtime != 5 {
		t.Error("content changed at ", p.Inode.Mtime)
	}
	// What a mount shows of one file isn't the time of others.
	s.View(func(v *View) error {
		if i, _ := v.t.inode(b.Root); i.Ctime >= ahead {
			t.Error("the folder has the file's time")
		}
		return nil
	})
}
