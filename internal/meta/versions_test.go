package meta

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// aver is a version as the simplest thing that could be right has it.
type aver struct {
	id     string // "" until the state has told it
	null   bool
	marker bool
	hash   byte // what it has
	tags   string
	mode   uint8
	until  int64
	hold   bool
	since  int64 // when it became old, or was made as a marker
	made   int64
	ctime  int64 // which counts for one without an id
}

func (v *aver) locked(now int64) bool { return v.hold || v.mode != 0 && v.until > now }

// apath is what a path has: what is in the folder, and the others, newest first.
type apath struct {
	cur *aver
	old []*aver
}

type versState struct {
	*snapState
	paths     map[string]*apath
	suspended bool
	rule      *LockRule
	last      byte
	r         *rand.Rand
}

func (x *versState) path(p string) *apath {
	if x.paths[p] == nil {
		x.paths[p] = &apath{}
	}
	return x.paths[p]
}

// shown is the id that a version goes by now.
func (a *apath) shown(v *aver) string {
	if v.null && (v == a.cur || a.cur == nil || !a.cur.null) {
		return NullVersion
	}
	return v.id
}

func tagsText(m map[string]string) string {
	s := ""
	for _, k := range slices.Sorted(maps.Keys(m)) {
		s += k + "=" + m[k] + ";"
	}
	return s
}

// receipts are for a chunk that the only server says it has.
func (x *versState) stored(h byte) (Hash, []Receipt) {
	return Hash{h}, []Receipt{{Hash: Hash{h}, Size: 10, Copy: Copy{Server: "s1", Disk: "d", Stamp: Stamp{h, byte(x.at >> 8), byte(x.at), 1}}}}
}

// folder says whether there is a folder, or something else, at a path.
func (x *versState) there(p string) (kind Kind) {
	x.view(func(v *View) {
		b, _ := v.t.bucket("demo")
		names, _, _ := SplitPath(p)
		if _, i := v.t.walk(b, names); i != nil {
			kind = i.Kind
		}
	})
	return kind
}

// blocked says whether a path can't have a file: a folder has its name, or a file
// that of a folder above it.
func (x *versState) blocked(p string) bool {
	if x.there(p) == Dir {
		return true
	}
	for n, c := range p {
		if c == '/' && x.there(p[:n]) != 0 && x.there(p[:n]) != Dir {
			return true
		}
	}
	return false
}

// push has what is in the folder become an older version.
func (a *apath) push(now int64) {
	v := *a.cur
	if v.null {
		for _, o := range a.old {
			o.null = false
		}
		v.id, v.made = "", now // it gets one by when it became old
	}
	v.since = now
	a.old, a.cur = append([]*aver{&v}, a.old...), nil
}

func (a *apath) dropNull() {
	a.old = slices.DeleteFunc(a.old, func(v *aver) bool { return v.null })
}

func (x *versState) put(p string, r *PutObject) Code {
	x.t.Helper()
	x.last++
	h, rec := x.stored(x.last)
	r.Bucket, r.Path, r.Pieces, r.Size, r.Receipts, r.Ticket, r.ETag = "demo", p, []Piece{{Hash: h, Size: 10}}, 10, rec, x.now(), fmt.Sprint("e", x.last)
	blocked := x.blocked(p)
	var i Inode
	c := x.do("put-object", r, &i)
	if blocked != (c == IsDir || c == NotDir) {
		x.t.Fatalf("put %s: %s, blocked %v", p, c, blocked)
	}
	if blocked {
		return c
	}
	if c != OK {
		return c
	}
	a := x.path(p)
	if a.cur != nil && (!x.suspended || !a.cur.null) {
		a.push(x.now())
	}
	if x.suspended {
		a.dropNull()
	}
	v := &aver{id: i.VersionID(), null: i.Ver == 0, hash: x.last, tags: tagsText(r.Tags), made: x.now(), ctime: x.now()}
	if v.null != x.suspended {
		x.t.Fatalf("put %s has id %s", p, v.id)
	}
	if r.Lock != nil {
		v.mode, v.until, v.hold = r.Lock.Mode, r.Lock.Until, r.Lock.Hold
	}
	if v.null {
		v.id = ""
	}
	if v.mode == 0 && x.rule != nil && x.rule.Mode != 0 {
		v.mode, v.until = x.rule.Mode, x.rule.until(x.now())
	}
	a.cur = v
	return OK
}

func (x *versState) delete(p string) {
	x.t.Helper()
	var g Gone
	x.must("remove-object", &RemoveObject{Bucket: "demo", Path: p}, &g)
	x.deleted(p, g)
}

func (x *versState) deleted(p string, g Gone) {
	a := x.path(p)
	if a.cur != nil && (!x.suspended || !a.cur.null) {
		a.push(x.now())
	}
	a.cur = nil
	if x.suspended {
		a.dropNull()
	}
	if !g.Marker || (g.Version == NullVersion) != x.suspended {
		x.t.Fatalf("delete %s: %+v", p, g)
	}
	if x.suspended {
		g.Version = ""
	}
	a.old = append([]*aver{{id: g.Version, null: x.suspended, marker: true, since: x.now(), made: x.now()}}, a.old...)
}

// restore is what follows when the newest was deleted.
func (x *versState) restore(p string, blocked bool) {
	a := x.path(p)
	if a.cur != nil || len(a.old) == 0 || a.old[0].marker || blocked {
		return
	}
	a.cur, a.old = a.old[0], a.old[1:]
	a.cur.ctime = x.now()
}

func (x *versState) deleteVersion(p string, bypass bool) {
	x.t.Helper()
	a := x.path(p)
	n := x.r.IntN(len(a.old)+1) - 1
	v := a.cur
	if n >= 0 {
		v = a.old[n]
	}
	if v == nil {
		return
	}
	blocked := x.blocked(p)
	c := x.do("remove-object", &RemoveObject{Bucket: "demo", Path: p, Version: a.shown(v), Bypass: bypass}, nil)
	if v.locked(x.now()) && !(bypass && v.mode == Governance && !v.hold) {
		if c != Retained {
			x.t.Fatalf("deleting the locked %s of %s: %q", v.id, p, c)
		}
		return
	}
	if c != OK {
		x.t.Fatalf("deleting %s of %s: %s", v.id, p, c)
	}
	if n < 0 {
		a.cur = nil
		x.restore(p, false)
		return
	}
	a.old = slices.Delete(a.old, n, n+1)
	if n == 0 && v.marker {
		x.restore(p, blocked)
	}
}

// ino is of the file in the folder.
func (x *versState) ino(p string) (i, parent *Inode) {
	x.view(func(v *View) {
		b, _ := v.t.bucket("demo")
		above, f := v.t.walkTo(b, p)
		if i = f; i != nil {
			parent = above[len(above)-1]
		}
	})
	return i, parent
}

func (x *versState) hash(v *View, ino uint64) byte {
	p, ok := v.t.piece(ino, 0)
	if !ok {
		return 0
	}
	return p.Hash[0]
}

// compare reads all there is, in pages of random size.
func (x *versState) compare() {
	x.t.Helper()
	x.check()
	want := map[string][]string{}
	line := func(id string, v *aver, latest bool) string {
		return fmt.Sprint(id, " ", v.marker, " ", latest, " ", v.hash, " ", v.tags, " ", v.mode, v.until, v.hold)
	}
	x.view(func(v *View) {
		q := &QVersions{Bucket: "demo", Max: 1 + x.r.IntN(7)}
		got, order := map[string][]string{}, []string{}
		for {
			l, err := v.Versions(q)
			if err != nil {
				x.t.Fatal(err)
			}
			if n := len(l.Versions); n > q.Max {
				x.t.Fatalf("%d versions of %d", n, q.Max)
			}
			for _, o := range l.Versions {
				if strings.HasSuffix(o.Path, "/") {
					continue // a folder that a mount had to do with
				}
				a := x.path(o.Path)
				if n := len(got[o.Path]) - map[bool]int{true: 1}[a.cur != nil]; n >= 0 && n < len(a.old) && a.shown(a.old[n]) == "" {
					a.old[n].id = o.ID
				}
				y := &aver{marker: o.Marker}
				f, err := v.Version(&QVersion{Bucket: "demo", Path: o.Path, ID: o.ID})
				if err != nil {
					x.t.Fatalf("version %s of %s: %v", o.ID, o.Path, err)
				}
				if f.Inode != nil {
					i := f.Inode
					y.hash, y.tags = x.hash(v, i.Ino), tagsText(i.Tags)
					if i.Lock != nil {
						y.mode, y.until, y.hold = i.Lock.Mode, i.Lock.Until, i.Lock.Hold
					}
				}
				got[o.Path] = append(got[o.Path], line(o.ID, y, o.Latest))
				if len(order) == 0 || order[len(order)-1] != o.Path {
					order = append(order, o.Path)
				}
			}
			if l.NextPath == "" {
				break
			}
			q.AfterPath, q.AfterID = l.NextPath, l.NextID
		}
		if !slices.IsSorted(order) || len(order) != len(got) {
			x.t.Fatalf("listed in the order %q", order)
		}
		for p, a := range x.paths {
			if a.cur != nil {
				want[p] = append(want[p], line(a.shown(a.cur), a.cur, true))
			}
			for n, o := range a.old {
				want[p] = append(want[p], line(a.shown(o), o, n == 0 && a.cur == nil && o.marker))
			}
		}
		if !maps.EqualFunc(got, want, slices.Equal) {
			for p := range x.paths {
				if !slices.Equal(got[p], want[p]) {
					x.t.Fatalf("%s has\n%s\nnot\n%s", p, strings.Join(got[p], "\n"), strings.Join(want[p], "\n"))
				}
			}
			x.t.Fatalf("got %v, not %v", got, want)
		}
		// One level at a time finds the same names.
		levels := map[string]bool{}
		for p := range want {
			n, _, sub := strings.Cut(p, "/")
			if sub {
				n += "/"
			}
			levels[n] = true
		}
		seen := map[string]bool{}
		for q = (&QVersions{Bucket: "demo", Delimiter: "/", Max: 1 + x.r.IntN(4)}); ; {
			l, err := v.Versions(q)
			if err != nil {
				x.t.Fatal(err)
			}
			for _, o := range l.Versions {
				if !levels[o.Path] || strings.Contains(o.Path, "/") {
					x.t.Fatalf("%s is on the first level", o.Path)
				}
			}
			for _, p := range l.Prefixes {
				if seen[p] || !levels[p] && x.there(strings.TrimSuffix(p, "/")) != Dir {
					x.t.Fatalf("prefix %s, once more or for nothing", p)
				}
				delete(levels, p)
				seen[p] = true
			}
			if l.NextPath == "" {
				break
			}
			q.AfterPath, q.AfterID = l.NextPath, l.NextID
		}
		for p := range levels {
			if strings.HasSuffix(p, "/") {
				x.t.Fatalf("prefix %s is missing", p)
			}
		}
	})
}

// Whatever S3 clients and mounts do, versions, delete markers and locks are as the
// simple model has them, chunks are counted right, and other masters that get the
// same log in other batches have the same state.
func TestVersionsModel(t *testing.T) {
	before := lifeSeen.Load()
	t.Run("seeds", func(t *testing.T) {
		for seed := range uint64(12) {
			t.Run(fmt.Sprint(seed), func(t *testing.T) { t.Parallel(); versionsModel(t, seed, seed%3 == 0) })
		}
	})
	if n := lifeSeen.Load() - before; n < 200 && !t.Failed() {
		t.Errorf("lifecycle rules deleted %d, which isn't enough to say anything", n)
	} else {
		t.Log("lifecycle rules deleted", n)
	}
}

func newVersState(t *testing.T, seed uint64, locks bool) *versState {
	x := &versState{snapState: newSnapState(t), paths: map[string]*apath{}, r: rand.New(rand.NewPCG(seed, 2))}
	x.noon(3)
	on := Versioned
	x.must("bucket-objects", &SetObjects{Bucket: "demo", Versioning: &on}, nil)
	if locks {
		x.rule = &LockRule{}
		x.must("bucket-objects", &SetObjects{Bucket: "demo", Lock: x.rule}, nil)
	}
	return x
}

func versionsModel(t *testing.T, seed uint64, locks bool) {
	x := newVersState(t, seed, locks)
	r := x.r
	names := []string{"a", "b", "d", "d/x", "d/y", "d/e/x", "da", "e/f"}
	snaps := []string{}
	for step := range 900 {
		p := names[r.IntN(len(names))]
		if r.IntN(10) == 0 {
			x.ahead += time.Duration(r.IntN(3 * int(time.Hour)))
		}
		if r.IntN(50) == 0 {
			x.life()
			x.compare()
		}
		switch n := r.IntN(100); {
		case n < 30:
			o := &PutObject{}
			if r.IntN(3) == 0 {
				o.Tags = map[string]string{"k": fmt.Sprint(r.IntN(3)), "a": "b"}
			}
			if locks && r.IntN(3) == 0 {
				o.Lock = &ObjectLock{Retention{uint8(1 + r.IntN(2)), x.now() + int64(time.Minute) + r.Int64N(int64(5*time.Hour))}, r.IntN(6) == 0}
			}
			x.put(p, o)
		case n < 45:
			x.delete(p)
		case n < 65:
			x.deleteVersion(p, r.IntN(3) == 0)
		case n < 72: // a mount changes it in place
			if i, _ := x.ino(p); i != nil {
				a := x.path(p)
				old := Hash{}
				x.view(func(v *View) { q, _ := v.t.piece(i.Ino, 0); old = q.ID() })
				h, rec := x.stored(x.last + 1)
				c := x.do("patch", &Patch{Ino: i.Ino, Swaps: []Swap{{Old: old, New: h, Size: 10}}, Receipts: rec, Ticket: x.now()}, nil)
				if a.cur.locked(x.now()) != (c == Retained) || c != OK && c != Retained {
					t.Fatalf("changing %s: %q", p, c)
				}
				if c == OK {
					x.last++
					a.cur.hash, a.cur.null, a.cur.ctime = x.last, true, x.now()
				}
			}
		case n < 78: // or removes it
			if i, d := x.ino(p); i != nil {
				a := x.path(p)
				c := x.do("remove", &Remove{Parent: d.Ino, Name: i.Name}, nil)
				if a.cur.locked(x.now()) != (c == Retained) || c != OK && c != Retained {
					t.Fatalf("removing %s: %q", p, c)
				}
				if c == OK {
					a.cur = nil
				}
			}
		case n < 84: // or gives it another name
			to := names[r.IntN(len(names))]
			i, d := x.ino(p)
			_, above := x.ino(to)
			if i == nil || p == to {
				break
			}
			if above == nil {
				if strings.Contains(to, "/") || x.there(to) != 0 {
					break
				}
				above = &Inode{Ino: x.b.Root}
			}
			from, into := x.path(p), x.path(to)
			c := x.do("rename", &Rename{FromParent: d.Ino, FromName: i.Name, ToParent: above.Ino, ToName: to[strings.LastIndexByte(to, '/')+1:]}, nil)
			if no := from.cur.locked(x.now()) || into.cur != nil && into.cur.locked(x.now()); no != (c == Retained) || c != OK && c != Retained {
				t.Fatalf("%s to %s: %q", p, to, c)
			}
			if c == OK {
				into.cur, from.cur = from.cur, nil
				into.cur.null, into.cur.ctime = true, x.now()
			}
		case n < 87:
			if locks {
				off := Suspended
				if c := x.do("bucket-objects", &SetObjects{Bucket: "demo", Versioning: &off}, nil); c != Retained {
					t.Fatalf("suspended although objects can be locked: %q", c)
				}
				break
			}
			to := Versioned
			if x.suspended = !x.suspended; x.suspended {
				to = Suspended
			}
			x.must("bucket-objects", &SetObjects{Bucket: "demo", Versioning: &to}, nil)
		case n < 93:
			a := x.path(p)
			v, m := a.cur, &MarkObject{Bucket: "demo", Path: p}
			if len(a.old) > 0 && r.IntN(2) == 0 {
				v = a.old[r.IntN(len(a.old))]
				m.Version = a.shown(v)
			}
			if v == nil || v.marker {
				if c := x.do("mark-object", m, nil); c != NoEntry {
					t.Fatalf("marking nothing: %q", c)
				}
				break
			}
			was, want := *v, OK
			switch {
			case !locks || r.IntN(3) == 0:
				m.SetTags, m.Tags = true, map[string]string{"t": fmt.Sprint(step)}
				v.tags = tagsText(m.Tags)
			case r.IntN(2) == 0:
				h := r.IntN(2) == 0
				m.Hold, v.hold = &h, h
			default:
				m.Retain, m.Bypass = &Retention{uint8(1 + r.IntN(2)), x.now() + int64(time.Minute) + r.Int64N(int64(5*time.Hour))}, r.IntN(2) == 0
				if r.IntN(3) == 0 {
					m.Retain = &Retention{}
				}
				weaker := m.Retain.Mode < v.mode || m.Retain.Until < v.until
				if v.mode != 0 && v.until > x.now()+int64(time.Second) && weaker && (v.mode == Compliance || !m.Bypass) {
					want = Retained
				}
				v.mode, v.until = m.Retain.Mode, m.Retain.Until
			}
			if c := x.do("mark-object", m, nil); c != want {
				t.Fatalf("%+v of %+v: %q, not %q", m, was, c, want)
			}
			if want != OK {
				*v = was
			}
		case n < 95:
			if locks {
				x.rule = &LockRule{}
				if r.IntN(2) == 0 {
					x.rule = &LockRule{Mode: uint8(1 + r.IntN(2)), Days: 1}
				}
				x.must("bucket-objects", &SetObjects{Bucket: "demo", Lock: x.rule}, nil)
			}
		case n < 96:
			for d := (VersionsDropped{More: true}); d.More; {
				q := &DropVersions{Bucket: "demo", Prefix: "d", After: d.After}
				d = VersionsDropped{}
				x.must("versions-drop", q, &d)
			}
			for p, a := range x.paths {
				if strings.HasPrefix(p, "d") {
					a.old = slices.DeleteFunc(a.old, func(v *aver) bool { return !v.locked(x.now()) })
				}
			}
		case n < 98: // with snapshots all goes on as before
			if len(snaps) > 0 && r.IntN(2) == 0 {
				x.must("snapshot-delete", &DeleteSnapshot{Bucket: "demo", Name: snaps[0]}, nil)
				snaps = snaps[1:]
				for some := true; some; x.view(func(v *View) { some = v.Dropping() }) {
					x.must("snapshots-drop", &DropSnapshots{}, nil)
				}
				break
			}
			snaps = append(snaps, fmt.Sprint("s", step))
			x.must("snapshot", &TakeSnapshot{Bucket: "demo", Name: snaps[len(snaps)-1]}, nil)
		default:
			var l []uint64
			x.view(func(v *View) { l = v.ToPurge(x.now(), 100) })
			if len(l) > 0 {
				x.must("purge", &Purge{Ino: l[0], Also: l[1:]}, nil)
			}
		}
		if x.last == 255 {
			x.last = 0
		}
		x.compare()
	}
	x.same()
	x.empty(snaps)
}

// same gives the log to others, in other batches, by way of a copy, and has the
// state rescued.
func (x *snapState) same() {
	x.t.Helper()
	open := func() *State {
		s, err := Open(x.t.TempDir(), 0, nil)
		if err != nil {
			x.t.Fatal(err)
		}
		x.t.Cleanup(func() { s.Close() })
		return s
	}
	_, want, err := x.s.Digest()
	if err != nil {
		x.t.Fatal(err)
	}
	a, b := open(), open()
	half := len(x.log) / 2
	for n := 0; n < len(x.log); {
		to := min(n+1+n%13, len(x.log))
		if n < half {
			to = min(to, half)
		}
		if n%3 == 0 {
			if err := a.WorkAhead(x.log[n:to]); err != nil {
				x.t.Fatal(err)
			}
		}
		if _, err := a.Apply(x.log[n:to]); err != nil {
			x.t.Fatal(err)
		}
		if n = to; n == half {
			var copy bytes.Buffer
			if err := a.Snapshot(&copy); err != nil {
				x.t.Fatal(err)
			}
			if err := b.Restore(&copy); err != nil {
				x.t.Fatal(err)
			}
		} else if n > half {
			if b.Applied().Index < uint64(n) {
				if _, err := b.Apply(x.log[b.Applied().Index:n]); err != nil {
					x.t.Fatal(err)
				}
			}
		}
	}
	for _, s := range []*State{a, b} {
		if _, got, err := s.Digest(); err != nil || got != want {
			x.t.Fatalf("another master has another state: %v", err)
		}
	}
}

// empty has nothing be left of all, once no lock is in the way any more.
func (x *versState) empty(snaps []string) {
	no := false
	x.ahead += 100 * 24 * time.Hour
	x.must("bucket-lifecycle", &SetLifecycle{Bucket: "demo"}, nil)
	for p, a := range x.paths {
		for _, v := range append([]*aver{a.cur}, a.old...) {
			if v != nil && v.hold {
				m := &MarkObject{Bucket: "demo", Path: p, Version: a.shown(v), Hold: &no}
				x.must("mark-object", m, nil)
			}
		}
		if a.cur != nil {
			x.must("remove-object", &RemoveObject{Bucket: "demo", Path: p, Version: a.shown(a.cur)}, nil)
			x.must("remove-object", &RemoveObject{Bucket: "demo", Path: p}, nil) // which may have come back
		}
	}
	if len(x.paths) > 0 && x.do("bucket-delete", &DeleteBucket{Name: "demo"}, nil) != NotEmpty {
		x.t.Fatal("deleted with versions left")
	}
	x.must("versions-drop", &DropVersions{Bucket: "demo"}, nil)
	for _, s := range snaps {
		x.must("snapshot-delete", &DeleteSnapshot{Bucket: "demo", Name: s}, nil)
	}
	for some := true; some; x.view(func(v *View) { some = v.Dropping() }) {
		x.must("snapshots-drop", &DropSnapshots{}, nil)
	}
	x.ahead += 2 * time.Hour
	for {
		var l []uint64
		if x.view(func(v *View) { l = v.ToPurge(x.now(), 100) }); len(l) == 0 {
			break
		}
		x.must("purge", &Purge{Ino: l[0], Also: l[1:]}, nil)
	}
	x.check()
	x.view(func(v *View) {
		for _, k := range []byte{kVersion, kNullVersion, kOldCount, kLife, kPiece, kRemoved} {
			v.t.scan(key(k), nil, false, func(k, _ []byte) bool { x.t.Fatalf("%q is left", k); return false })
		}
		v.t.scan(key(kChunk), nil, true, func(_, val []byte) bool {
			if unpackChunk(val).Used() {
				x.t.Fatal("a chunk is in use still")
			}
			return true
		})
	})
}
