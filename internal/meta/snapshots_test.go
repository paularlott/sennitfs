package meta

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// snapState is a state with one bucket, whose commands fill what is in the way.
type snapState struct {
	t  *testing.T
	s  *State
	at uint64
	b  Bucket

	ahead time.Duration // of a second for each entry
	log   []mlog.Entry
}

func (x *snapState) now() int64 { return int64(x.at)*int64(time.Second) + int64(x.ahead) }

func newSnapState(t *testing.T) *snapState {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	x := &snapState{t: t, s: s}
	x.must("init", &Init{ChunkSize: 4096}, nil)
	h := int64(time.Hour)
	x.must("timing", &SetTiming{Timing: Timing{Ticket: 100 * h, Unused: h, Session: h, Removed: h, Build: h}}, nil)
	x.must("server-put", &PutServer{Server: Server{ID: "s1", Machine: "m", Addr: "a"}}, nil)
	x.must("bucket-create", &CreateBucket{Name: "demo", Copies: 1}, &x.b)
	return x
}

func (x *snapState) do(op string, body, out any) Code {
	x.t.Helper()
	for {
		x.at++
		c := NewCommand(op, body)
		c.Now = x.now()
		x.log = append(x.log, mlog.Entry{Index: x.at, Epoch: 64, Data: Encode(c)})
		r, err := x.s.Apply(x.log[len(x.log)-1:])
		if err != nil {
			x.t.Fatal(err)
		}
		a := r[0].(*Reply)
		if a.Err != nil && a.Err.Code == Unfilled {
			x.fill(a.Err.Ino)
			continue
		}
		if a.Err != nil {
			return a.Err.Code
		}
		if out != nil {
			if err := Decode(a.Body, out); err != nil {
				x.t.Fatal(err)
			}
		}
		return OK
	}
}

func (x *snapState) must(op string, body, out any) {
	x.t.Helper()
	if c := x.do(op, body, out); c != OK {
		x.t.Fatalf("%s %+v: %s", op, body, c)
	}
}

func (x *snapState) view(fn func(v *View)) {
	if err := x.s.View(func(v *View) error { fn(v); return nil }); err != nil {
		x.t.Fatal(err)
	}
}

func (x *snapState) fill(dir uint64) {
	for {
		var l []uint64
		x.view(func(v *View) {
			if n := v.Next(dir); n != 0 {
				l = v.Unfilled(n, n)
			}
		})
		if len(l) == 0 {
			return
		}
		x.must("fill", &Fill{Inos: l}, nil)
	}
}

func (x *snapState) check() {
	x.t.Helper()
	x.view(func(v *View) {
		if l := v.Check(); len(l) > 0 {
			x.t.Fatal(strings.Join(l, "\n"))
		}
	})
}

// tree is what is in a folder, without filling anything: path -> what it is.
func (v *View) tree(dir uint64, base string, out map[string]string) {
	dir = v.t.content(dir)
	if _, ok := v.t.like(dir); ok {
		panic("a folder with another owner is unfilled")
	}
	v.entries(dir, "", func(k string, ino uint64) bool {
		i, _ := v.t.inode(ino)
		s := fmt.Sprint(i.Kind, i.Mode, i.UID, i.Size)
		for idx := range uint64(8) {
			if p, ok := v.t.piece(ino, idx); ok {
				s += fmt.Sprintf(" %d:%x", idx, p.Hash[:3])
			}
		}
		out[base+strings.TrimSuffix(k, "/")] = s
		if i.Kind == Dir {
			v.tree(ino, base+k, out)
		}
		return true
	})
}

func (x *snapState) tree(dir uint64) map[string]string {
	m := map[string]string{}
	x.view(func(v *View) { v.tree(dir, "", m) })
	return m
}

// diff walks Differences and makes the old tree into the new one with it.
func (x *snapState) diff(old, new string, was map[string]string) map[string]string {
	x.t.Helper()
	m := maps.Clone(was)
	if m == nil {
		m = map[string]string{}
	}
	drop := func(p string) {
		for k := range m {
			if k == p || strings.HasPrefix(k, p+"/") {
				delete(m, k)
			}
		}
	}
	var walk func(path string)
	walk = func(path string) {
		for after := ""; ; {
			var d *Differences
			var err error
			x.view(func(v *View) {
				d, err = v.Differences(&QDifferences{Bucket: "demo", Old: old, New: new, Path: path, After: after})
			})
			if err != nil {
				x.t.Fatal(err)
			}
			for _, c := range d.List {
				if c.New == nil {
					if s := m[path+c.Name]; s != "" && strings.HasPrefix(s, fmt.Sprint(c.Old)+" ") {
						drop(path + c.Name)
					}
				}
			}
			for _, c := range d.List {
				if c.New == nil {
					continue
				}
				if c.Old == 0 && c.New.Kind != Dir {
					drop(path + c.Name)
				}
				s := fmt.Sprint(c.New.Kind, c.New.Mode, c.New.UID, c.New.Size)
				x.view(func(v *View) {
					for idx := range uint64(8) {
						if p, ok := v.t.piece(c.New.Ino, idx); ok {
							s += fmt.Sprintf(" %d:%x", idx, p.Hash[:3])
						}
					}
				})
				m[path+c.Name] = s
				if c.Within {
					walk(path + c.Name + "/")
				}
			}
			if after = d.After; after == "" {
				return
			}
		}
	}
	walk("")
	return m
}

// Whatever is changed, cloned and deleted, each snapshot keeps what the bucket
// had when it was made, and nothing is left of those that are deleted.
func TestSnapshotsModel(t *testing.T) {
	for seed := range uint64(10) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { t.Parallel(); snapshotsModel(t, seed) })
	}
}

func snapshotsModel(t *testing.T, seed uint64) {
	x := newSnapState(t)
	r := rand.New(rand.NewPCG(seed, 1))
	want := map[string]map[string]string{} // of each snapshot
	last := byte(0)
	// A random folder or file, of the bucket or of a snapshot.
	pick := func(root uint64, kind Kind) *Inode {
		var l []*Inode
		var walk func(dir uint64)
		walk = func(dir uint64) {
			x.fill(dir)
			var in []uint64
			x.view(func(v *View) {
				i, _ := v.t.inode(dir)
				if kind == Dir {
					l = append(l, i)
				}
				v.entries(dir, "", func(_ string, ino uint64) bool {
					if i, _ := v.t.inode(ino); i.Kind == Dir {
						in = append(in, ino)
					} else if i.Kind == kind {
						l = append(l, i)
					}
					return true
				})
			})
			for _, d := range in {
				walk(d)
			}
		}
		if root != x.b.Root {
			walk(root)
		} else { // without filling, as a client wouldn't
			x.view(func(v *View) {
				for _, i := range all[Inode](v, kInode) {
					if i.Kind == kind && i.Snap == 0 && i.Unlinked == 0 {
						l = append(l, i)
					}
				}
			})
		}
		if len(l) == 0 {
			return nil
		}
		return l[r.IntN(len(l))]
	}
	names := []string{"a", "b", "c", "d", "e"}
	snaps := func() []string { return slices.Sorted(maps.Keys(want)) }
	inoOf := func(name string) (ino uint64) {
		x.view(func(v *View) {
			for _, s := range v.SnapshotsOf(x.b.ID) {
				if s.Name == name {
					ino = s.Ino
				}
			}
		})
		return ino
	}
	for step := range 700 {
		name := names[r.IntN(len(names))]
		switch n := r.IntN(100); {
		case n < 30:
			k, d := File, pick(x.b.Root, Dir)
			if r.IntN(2) == 0 {
				k = Dir
			}
			x.do("make", &Make{Parent: d.Ino, Name: name, Kind: k, Mode: 0700 + uint32(r.IntN(64))}, nil)
		case n < 50:
			if f := pick(x.b.Root, File); f != nil {
				last++
				idx, h := uint64(r.IntN(6)), Hash{last, byte(seed)}
				old := Hash{}
				x.view(func(v *View) {
					if p, ok := v.t.piece(f.Ino, idx); ok {
						old = p.Hash
					}
				})
				x.must("patch", &Patch{Ino: f.Ino, Swaps: []Swap{{Idx: idx, Old: old, New: h, Size: 10}}, GrowTo: idx*4096 + 10,
					Receipts: []Receipt{{Hash: h, Size: 10, Copy: Copy{Server: "s1", Disk: "d", Stamp: Stamp{last, 1}}}}, Ticket: int64(x.at) * int64(time.Second)}, nil)
			}
		case n < 58:
			a, b := pick(x.b.Root, Dir), pick(x.b.Root, Dir)
			x.do("rename", &Rename{FromParent: a.Ino, FromName: name, ToParent: b.Ino, ToName: names[r.IntN(len(names))]}, nil)
		case n < 60:
			x.do("remove-tree", &RemoveTree{Parent: pick(x.b.Root, Dir).Ino, Name: name}, nil)
		case n < 66:
			d := pick(x.b.Root, Dir)
			x.do("remove", &Remove{Parent: d.Ino, Name: name, Dir: r.IntN(2) == 0}, nil)
		case n < 70:
			m := uint32(r.IntN(512))
			if d := pick(x.b.Root, Dir); d.Ino != x.b.Root {
				x.must("setattr", &SetAttr{Ino: d.Ino, Attrs: Attrs{Mode: &m}}, nil)
			}
		case n < 76: // a clone, also out of a snapshot
			from := pick(x.b.Root, Dir)
			if l := snaps(); len(l) > 0 && r.IntN(2) == 0 {
				from = pick(inoOf(l[r.IntN(len(l))]), Dir)
			}
			var to Inode
			if x.do("make", &Make{Parent: pick(x.b.Root, Dir).Ino, Name: name, Kind: Dir}, &to) == OK {
				c := &Clone{From: from.Ino, Ino: to.Ino}
				if r.IntN(2) == 0 {
					u := uint32(r.IntN(9))
					c.UID = &u
				}
				x.do("clone", c, nil)
			}
		case n < 82:
			var l []uint64
			if x.view(func(v *View) { l = v.Unfilled(0, 0) }); len(l) > 0 {
				x.must("fill", &Fill{Inos: l}, nil)
			}
		case n < 90:
			for { // the model reads what is there, for which no folder with another owner may be unfilled
				var l []uint64
				if x.view(func(v *View) { l = v.Unfilled(0, 0) }); len(l) == 0 {
					break
				}
				x.must("fill", &Fill{Inos: l}, nil)
			}
			s := fmt.Sprintf("s%03d", step)
			x.must("snapshot", &TakeSnapshot{Bucket: "demo", Name: s}, nil)
			want[s] = x.tree(x.b.Root)
		case n < 95:
			if l := snaps(); len(l) > 0 {
				s := l[r.IntN(len(l))]
				x.must("snapshot-delete", &DeleteSnapshot{Bucket: "demo", Name: s}, nil)
				delete(want, s)
			}
		case n < 98:
			x.must("snapshots-drop", &DropSnapshots{}, nil)
		default:
			x.must("trees-drop", &DropTrees{}, nil)
		}
		x.check()
		l := snaps()
		if len(l) == 0 || step%5 != 0 {
			continue
		}
		s := l[r.IntN(len(l))]
		if got := x.tree(inoOf(s)); !maps.Equal(got, want[s]) {
			t.Fatalf("step %d: snapshot %s has\n%v, not\n%v", step, s, got, want[s])
		}
		old := l[r.IntN(len(l))]
		if got := x.diff(old, s, want[old]); !maps.Equal(got, want[s]) {
			t.Fatalf("step %d: from %s to %s:\n%v, not\n%v", step, old, s, got, want[s])
		}
		if got := x.diff("", s, nil); !maps.Equal(got, want[s]) {
			t.Fatalf("step %d: %s from nothing:\n%v, not\n%v", step, s, got, want[s])
		}
	}
	for _, s := range snaps() {
		if x.fill(inoOf(s)); !maps.Equal(x.tree(inoOf(s)), want[s]) {
			t.Fatalf("snapshot %s, filled, differs", s)
		}
		x.must("snapshot-delete", &DeleteSnapshot{Bucket: "demo", Name: s}, nil)
	}
	for some := true; some; x.view(func(v *View) { some = v.Dropping() }) {
		x.must("snapshots-drop", &DropSnapshots{}, nil)
	}
	for some := true; some; x.view(func(v *View) { some, _ = v.TreesLeft() }) {
		x.must("trees-drop", &DropTrees{}, nil)
	}
	x.check()
	x.view(func(v *View) {
		for _, i := range all[Inode](v, kInode) {
			if i.Kind == Dir && i.Parent == 0 && i.Ino != x.b.Root && i.Snap == 0 {
				t.Fatalf("removed folder %+v is left", i)
			}
			if i.Snap == InSnapshot {
				t.Fatalf("%+v is left", i)
			}
		}
	})
}

func TestSnapshotRules(t *testing.T) {
	x := newSnapState(t)
	is := func(what string, got, want Code) {
		t.Helper()
		if got != want {
			t.Errorf("%s came to %q, not %q", what, got, want)
		}
	}
	hour := int64(time.Hour)
	set := func(r ...SnapRule) *SetSnapshots { return &SetSnapshots{Bucket: "demo", Rules: &r} }
	is("too often", x.do("snapshot-rules", set(SnapRule{Every: 1, Keep: hour}), nil), Invalid)
	is("gone before the next", x.do("snapshot-rules", set(SnapRule{Every: 2 * hour, Keep: hour}), nil), Invalid)
	is("not hidden", x.do("snapshot-rules", &SetSnapshots{Bucket: "demo", Folder: "snaps"}, nil), Invalid)
	x.must("snapshot-rules", set(SnapRule{Every: hour, Keep: 3 * hour}, SnapRule{Every: 24 * hour, Keep: 72 * hour}), nil)

	var d, f, old Inode
	x.must("make", &Make{Parent: x.b.Root, Name: "d", Kind: Dir}, &d)
	x.must("make", &Make{Parent: d.Ino, Name: "f", Kind: File}, &f)
	auto := &TakeSnapshot{Bucket: "demo", Name: "auto", Due: true}
	var one Snapshot
	is("the first", x.do("snapshot", auto, &one), OK)
	if one.Until-one.At != 72*hour || one.Files != 2 {
		t.Errorf("%+v", one)
	}
	is("another at once", x.do("snapshot", auto, nil), Changed)
	is("deleting it as if it was over", x.do("snapshot-delete", &DeleteSnapshot{Bucket: "demo", Name: "auto", Expired: true}, nil), Changed)
	x.view(func(v *View) {
		if due, over := v.SnapshotsNow(one.At+hour, 0); len(due) != 1 || len(over) != 0 {
			t.Error("after an hour", due, over)
		}
		if _, over := v.SnapshotsNow(one.At+72*hour, 0); len(over) != 1 {
			t.Error("after three days", over)
		}
		snaps, err := v.Lookup(x.b.Root, ".snapshots")
		if err != nil {
			t.Fatal(err)
		}
		if l, _, _ := v.ReadDir(x.b.Root, "", 10); len(l) != 1 {
			t.Errorf("%d are listed", len(l))
		}
		if up, err := v.Lookup(snaps.Ino, ".."); err != nil || up.Ino != x.b.Root {
			t.Error("above it", up, err)
		}
	})
	x.fill(one.Ino)
	x.view(func(v *View) {
		i, err := v.Path("demo", ".snapshots/auto/d/")
		if err != nil {
			t.Fatal(err)
		}
		old = *i
		if p := v.PathOf(i.Ino); p != "demo/.snapshots/auto/d" {
			t.Error(p)
		}
	})
	mode := uint32(0)
	for what, c := range map[string]Code{
		"making in it":        x.do("make", &Make{Parent: old.Ino, Name: "x", Kind: File}, nil),
		"making beside them":  x.do("make", &Make{Parent: x.inoAt("", ".snapshots"), Name: "x", Kind: Dir}, nil),
		"its mode":            x.do("setattr", &SetAttr{Ino: old.Ino, Attrs: Attrs{Mode: &mode}}, nil),
		"removing from it":    x.do("remove", &Remove{Parent: old.Ino, Name: "f"}, nil),
		"moving out of it":    x.do("rename", &Rename{FromParent: one.Ino, FromName: "d", ToParent: x.b.Root, ToName: "y"}, nil),
		"moving into it":      x.do("rename", &Rename{FromParent: x.b.Root, FromName: "d", ToParent: one.Ino, ToName: "y"}, nil),
		"moving them all":     x.do("rename", &Rename{FromParent: x.b.Root, FromName: ".snapshots", ToParent: x.b.Root, ToName: "y"}, nil),
		"an object in it":     x.do("put-object", &PutObject{Bucket: "demo", Path: ".snapshots/auto/d/o"}, nil),
		"deleting one by S3":  x.do("remove-object", &RemoveObject{Bucket: "demo", Path: ".snapshots/auto/d/f"}, nil),
		"a link to its files": x.do("link", &Link{Ino: x.inoAt(".snapshots/auto/d", "f"), Parent: x.b.Root, Name: "l"}, nil),
	} {
		is(what, c, ReadOnly)
	}
	is("a file named like the folder", x.do("make", &Make{Parent: x.b.Root, Name: ".snapshots", Kind: File}, nil), Exists)
	x.must("snapshot-rules", &SetSnapshots{Bucket: "demo", Folder: ".old"}, nil)
	x.view(func(v *View) {
		if _, err := v.Path("demo", ".old/auto/d/"); err != nil {
			t.Error(err)
		}
		if b, _ := v.Bucket("demo"); len(b.SnapRules()) != 2 {
			t.Error("the rules are gone")
		}
	})
	x.must("remove", &Remove{Parent: d.Ino, Name: "f"}, nil)
	x.must("remove", &Remove{Parent: x.b.Root, Name: "d", Dir: true}, nil)
	is("a bucket with snapshots", x.do("bucket-delete", &DeleteBucket{Name: "demo"}, nil), NotEmpty)
	x.must("snapshot-delete", &DeleteSnapshot{Bucket: "demo", Name: "auto"}, nil)
	x.must("bucket-delete", &DeleteBucket{Name: "demo"}, nil)
	x.must("snapshots-drop", &DropSnapshots{}, nil)
	x.check()
}

func (x *snapState) inoAt(dir, name string) (ino uint64) {
	x.view(func(v *View) {
		i, err := v.Inode(x.b.Root)
		if dir != "" {
			i, err = v.Path("demo", dir+"/")
		}
		if err != nil {
			x.t.Fatal(err)
		}
		if i, err = v.Lookup(i.Ino, name); err != nil {
			x.t.Fatal(err)
		}
		ino = i.Ino
	})
	return ino
}

// Nobody can delete one that is locked before its time, whatever they change, and
// then it goes by itself.
func TestSnapshotLocks(t *testing.T) {
	x := newSnapState(t)
	is := func(what string, got, want Code) {
		t.Helper()
		if got != want {
			t.Errorf("%s came to %q, not %q", what, got, want)
		}
	}
	hour := int64(time.Hour)
	set := func(r ...SnapRule) *SetSnapshots { return &SetSnapshots{Bucket: "demo", Rules: &r} }
	gone := func(name string, expired bool) Code {
		return x.do("snapshot-delete", &DeleteSnapshot{Bucket: "demo", Name: name, Expired: expired}, nil)
	}
	is("without a time", x.do("snapshot", &TakeSnapshot{Bucket: "demo", Name: "a", Lock: true}, nil), Invalid)
	var a, b, c Snapshot
	x.must("snapshot", &TakeSnapshot{Bucket: "demo", Name: "a", Keep: 2 * hour, Lock: true}, &a)
	if a.Locked != a.Until || a.Locked != a.At+2*hour {
		t.Errorf("%+v", a)
	}
	// Two rules at once: kept for the longest, locked for as long as the one with a lock says.
	x.must("snapshot-rules", set(SnapRule{Every: hour, Keep: 3 * hour, Lock: true}, SnapRule{Every: 24 * hour, Keep: 72 * hour}), nil)
	x.must("snapshot", &TakeSnapshot{Bucket: "demo", Name: "b", Due: true}, &b)
	if b.Locked != b.At+3*hour || b.Until != b.At+72*hour {
		t.Errorf("%+v", b)
	}
	// Ending the rules, another folder and a new snapshot of that name change nothing.
	x.must("snapshot-rules", set(), nil)
	x.must("snapshot-rules", &SetSnapshots{Bucket: "demo", Folder: ".old"}, nil)
	is("one of that name", x.do("snapshot", &TakeSnapshot{Bucket: "demo", Name: "a", Keep: 1}, nil), Exists)
	is("deleting it", gone("a", false), Retained)
	is("as if it was over", gone("a", true), Changed)
	is("the rule's", gone("b", false), Retained)
	is("the bucket", x.do("bucket-delete", &DeleteBucket{Name: "demo"}, nil), NotEmpty)

	x.ahead += time.Duration(2*hour) + time.Minute
	x.view(func(v *View) {
		if _, over := v.SnapshotsNow(x.now(), 0); len(over) != 1 || over[0].Name != "a" {
			t.Error("over are", over)
		}
	})
	is("when its time is over", gone("a", true), OK)
	is("the other one still", gone("b", false), Retained)
	x.ahead += time.Duration(hour)
	is("the other one, kept but no longer locked", gone("b", false), OK)
	x.must("snapshot", &TakeSnapshot{Bucket: "demo", Name: "c", Keep: hour}, &c)
	if c.Locked != 0 {
		t.Errorf("%+v", c)
	}
	is("one that isn't locked", gone("c", false), OK)
	x.must("bucket-delete", &DeleteBucket{Name: "demo"}, nil)
	x.must("snapshots-drop", &DropSnapshots{}, nil)
	x.check()
}

func TestSnapshotSlots(t *testing.T) {
	at := func(s string) int64 {
		x, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return x.UnixNano()
	}
	const day, week = 24 * int64(time.Hour), 7 * 24 * int64(time.Hour)
	for _, c := range []struct {
		every     int64
		zone      int
		last, now string
		due       bool
	}{
		{day, 0, "2026-12-31 15:00", "2026-12-31 23:59", false},
		{day, 0, "2026-12-31 15:00", "2027-01-01 00:00", true},
		{day, 8 * 3600, "2026-12-31 15:00", "2026-12-31 16:00", true}, // midnight there
		{week, 0, "2026-12-31 15:00", "2027-01-03 23:59", false},      // a Sunday
		{week, 0, "2026-12-31 15:00", "2027-01-04 00:00", true},
	} {
		r := SnapRule{Every: c.every, Last: at(c.last)}
		if r.Due(at(c.now), c.zone) != c.due {
			t.Errorf("%+v", c)
		}
	}
}

func TestSnapRules(t *testing.T) {
	for in, want := range map[string]string{"1h=2d": "hourly=2d", "24h=30d": "daily=30d", "weekly=12w": "weekly=12w", "15m=90m": "15m=90m", "7d=28d": "weekly=4w", "6h=1.5d": "6h=36h", "1d=30d,lock": "daily=30d,lock"} {
		r, err := ParseSnapRule(in)
		if got := ShowSnapRules([]SnapRule{r}); err != nil || got != want {
			t.Errorf("%s: %s, %v", in, got, err)
		}
	}
	for _, in := range []string{"1h", "1h=", "x=1d", "=1d", "-1h=1d", "0h=1d", "1d=,lock", "1d=30d,locked"} {
		if _, err := ParseSnapRule(in); err == nil {
			t.Error(in)
		}
	}
}
