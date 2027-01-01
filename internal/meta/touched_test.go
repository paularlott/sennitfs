package meta

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// A folder gets the time that a mount says it changed at, but not before all
// masters know of that: one of the version before leaves it out.
func TestTouched(t *testing.T) {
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
	var b Bucket
	var d, e Inode
	do("init", &Init{ChunkSize: 1 << 20}, nil)
	do("level", &SetLevel{touchedLevel - 1}, nil)
	do("bucket-create", &CreateBucket{Name: "files", Copies: 1}, &b)
	do("make", &Make{Parent: b.Root, Name: "d", Kind: Dir, Mode: 0755}, &d)
	do("make", &Make{Parent: b.Root, Name: "e", Kind: Dir, Mode: 0755}, &e)
	is := func(dir uint64, want int64) {
		t.Helper()
		s.View(func(v *View) error {
			i, ok := v.t.inode(dir)
			if !ok {
				t.Fatal("no folder")
			}
			if want == 0 {
				want = i.Ctime // now
			}
			if i.Mtime != want {
				t.Errorf("changed at %d, not %d", i.Mtime, want)
			}
			return nil
		})
	}
	file := func(name string, at int64) {
		t.Helper()
		do("make", &Make{Parent: d.Ino, Name: name, Kind: File, Touched: at}, nil)
	}
	set := func(dir uint64, at int64) {
		t.Helper()
		do("setattr", &SetAttr{Ino: dir, Attrs: Attrs{Mtime: &at}}, nil)
	}
	ahead, future, past := int64(1)<<40, int64(1)<<50, int64(-100) // the log's time is a few ns
	file("old", ahead)
	is(d.Ino, 0)
	do("level", &SetLevel{touchedLevel}, nil)

	// The mount's clock is ahead.
	file("a", ahead)
	is(d.Ino, ahead)
	file("b", ahead-5) // done earlier, saved later
	is(d.Ino, ahead)
	mode := uint32(0700)
	do("setattr", &SetAttr{Ino: d.Ino, Attrs: Attrs{Mode: &mode}}, nil)
	do("remove-many", &RemoveMany{Items: []Remove{{Parent: d.Ino, Name: "a", Touched: ahead - 3}, {Parent: d.Ino, Name: "b", Touched: ahead - 4}}}, nil)
	is(d.Ino, ahead)
	file("c", ahead+1)
	is(d.Ino, ahead+1)

	// Somebody else, by the master's clock.
	file("s3", 0)
	is(d.Ino, ahead+2)
	file("late", ahead)
	is(d.Ino, ahead+2)
	file("nfs", 0)
	is(d.Ino, ahead+3)
	set(d.Ino, future)
	file("s3 too", 0)
	s.View(func(v *View) error {
		if i, _ := v.t.inode(d.Ino); i.Mtime >= ahead {
			t.Errorf("a time in the future stayed: %d", i.Mtime)
		}
		return nil
	})
	file("mount", ahead+4)
	is(d.Ino, ahead+4)

	// A time that somebody set to be in the future counts until something changes.
	set(d.Ino, future)
	is(d.Ino, future)
	file("d", ahead+6)
	is(d.Ino, ahead+6)
	file("e", ahead+5)
	is(d.Ino, ahead+6)

	// One in the past does too.
	set(e.Ino, past)
	is(e.Ino, past)
	do("rename", &Rename{FromParent: d.Ino, FromName: "c", ToParent: e.Ino, ToName: "c", Touched: past + 10}, nil)
	is(d.Ino, ahead+6)
	is(e.Ino, past+10)
	do("remove-many", &RemoveMany{Items: []Remove{{Parent: e.Ino, Name: "c", Touched: past + 5}}}, nil)
	is(e.Ino, past+10)
	do("make", &Make{Parent: e.Ino, Name: "now", Kind: File}, nil)
	is(e.Ino, 0)
}
