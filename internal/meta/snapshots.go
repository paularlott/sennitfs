package meta

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// A snapshot is what a bucket had in it at one moment. It is a folder like the
// bucket's root (see like.go) in a folder of the bucket for all of them, which is
// found by its name but not listed, so that nobody walks through it by accident.
//
// Making one costs one record. What is in it stays unfilled until somebody looks
// into it or changes what it is like, and then only that folder is filled. If
// several are the same there, each is like the next younger one, and only the
// youngest is like the bucket's own folder. So a change fills one of them,
// however many there are.
//
// Nothing in a snapshot can be changed: whatever tries to save such an inode is
// refused, but for filling and what is done here.

// Inode.Snap
const (
	InSnapshot uint8 = 1 // a snapshot, or in one
	Snapshots  uint8 = 2 // the folder with them
)

// SnapshotFolder is its name in buckets that don't have another.
const SnapshotFolder = ".snapshots"

// MaxSnapshots is for one bucket.
const MaxSnapshots = 5000

// SnapRule has a snapshot made regularly.
type SnapRule struct {
	Every int64 `msgpack:"e"` // nanoseconds
	Keep  int64 `msgpack:"k"`
	Last  int64 `msgpack:"l,omitempty"` // when one was made for it
	Lock  bool  `msgpack:"o,omitempty"` // nobody can delete one before its time is over
}

// Snapshotting is what a bucket has for its snapshots.
type Snapshotting struct {
	Dir    uint64     `msgpack:"d,omitempty"` // the folder with them, 0 before it is needed
	Folder string     `msgpack:"f"`
	Rules  []SnapRule `msgpack:"r,omitempty"`
}

// SnapshotFolder is the name of the folder with its snapshots.
func (b *Bucket) SnapshotFolder() string {
	if b.Snaps == nil {
		return SnapshotFolder
	}
	return b.Snaps.Folder
}

// SnapRules are those it has.
func (b *Bucket) SnapRules() []SnapRule {
	if b.Snaps == nil {
		return nil
	}
	return b.Snaps.Rules
}

// Snapshot is one of a bucket.
type Snapshot struct {
	Ino    uint64 `msgpack:"i"`
	Bucket uint32 `msgpack:"b"`
	Name   string `msgpack:"n"`
	At     int64  `msgpack:"t"`
	Until  int64  `msgpack:"u,omitempty"` // it is deleted then, 0: never by itself
	Locked int64  `msgpack:"l,omitempty"` // nobody can delete it before then
	For    string `msgpack:"o,omitempty"` // what it was sent to, for the next time
	Files  int64  `msgpack:"f"`           // of the bucket at that moment, and folders
	Bytes  int64  `msgpack:"s"`
}

type (
	// SetSnapshots changes when snapshots are made and where they are found. What
	// is nil or "" stays.
	SetSnapshots struct {
		Bucket string      `msgpack:"b"`
		Folder string      `msgpack:"f,omitempty"`
		Rules  *[]SnapRule `msgpack:"r,omitempty"`
	} // Bucket
	// TakeSnapshot makes one.
	TakeSnapshot struct {
		Bucket string `msgpack:"b"`
		Name   string `msgpack:"n"` // a number is added if it is taken, and Due
		Keep   int64  `msgpack:"k,omitempty"`
		Lock   bool   `msgpack:"l,omitempty"` // for as long as it is kept
		For    string `msgpack:"o,omitempty"`
		// Due is for the active master: only if a rule says so now, with its time to
		// keep. Zone is how many seconds its clock is before UTC.
		Due  bool `msgpack:"d,omitempty"`
		Zone int  `msgpack:"z,omitempty"`
	} // Snapshot
	// DeleteSnapshot takes one away. Its content goes bit by bit after that.
	DeleteSnapshot struct {
		Bucket  string `msgpack:"b"`
		Name    string `msgpack:"n"`
		Expired bool   `msgpack:"x,omitempty"` // only if its time is over
	}
	// DropSnapshots goes on with what is left of deleted ones.
	DropSnapshots struct{}
)

func snapKey(bucket uint32, name string) []byte {
	return key(kSnapshot, be8(uint64(bucket)), []byte(name))
}

// notSnapshot is passed up by panic, as anything may try to change one.
type notSnapshot struct{ i *Inode }

func (e notSnapshot) refusal() *Error {
	return errf(ReadOnly, "%q belongs to a snapshot, which can't be changed", e.i.Name)
}

// guard refuses a change to a snapshot by anybody.
func (t *tx) guard(i *Inode) {
	if i.Snap != 0 && !t.filling && !t.snaps {
		panic(notSnapshot{i})
	}
}

// snapshots returns the folder with a bucket's snapshots, if a name in the
// bucket's root is that.
func (t *tx) snapshots(root uint64, name string) (*Inode, bool) {
	if name[0] != '.' {
		return nil, false
	}
	v, ok := t.get(key(kSnapDir, be8(root)))
	if !ok || string(v[8:]) != name {
		return nil, false
	}
	return t.inode(be8u(v))
}

// ValidSnapshot says whether a snapshot can have a name.
func ValidSnapshot(n string) bool { return ValidName(n) && len(n) <= 200 && n[0] != '.' }

func (t *tx) setSnaps(b *Bucket, folder string) (*Inode, *Error) {
	if b.Snaps == nil {
		b.Snaps = &Snapshotting{Folder: SnapshotFolder}
	}
	if folder == "" {
		folder = b.Snaps.Folder
	}
	if !ValidName(folder) || folder[0] != '.' {
		return nil, errf(Invalid, "the folder for snapshots has to begin with a dot, as it isn't listed: %q", folder)
	}
	if i, ok := t.lookup(b.Root, folder); ok && i.Snap == 0 {
		return nil, errf(Exists, "bucket %s has something named %s already", b.Name, folder)
	}
	var i *Inode
	if b.Snaps.Dir == 0 {
		b.Snaps.Dir = t.newIno()
		i = &Inode{Ino: b.Snaps.Dir, Bucket: b.ID, Kind: Dir, Mode: 0555, Mtime: t.now, Parent: b.Root, ChunkSize: b.ChunkSize, Snap: Snapshots}
	} else if i, _ = t.inode(b.Snaps.Dir); i == nil {
		return nil, errf(Internal, "the snapshots of bucket %s are missing", b.Name)
	}
	if i.Name != folder {
		b.Snaps.Folder, i.Name = folder, folder
		t.changed(i)
		t.put(key(kSnapDir, be8(b.Root)), append(be8(i.Ino), folder...))
		if root, ok := t.inode(b.Root); ok {
			t.changed(root) // others may have noted that there is nothing of that name
		}
	}
	return i, nil
}

func setSnapshots(t *tx, r *SetSnapshots) (any, *Error) {
	t.snaps = true
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	if _, err := t.setSnaps(b, r.Folder); err != nil {
		return nil, err
	}
	if r.Rules != nil {
		if len(*r.Rules) > 10 {
			return nil, errf(Invalid, "more than 10 rules")
		}
		var rules []SnapRule
		for _, x := range *r.Rules {
			switch {
			case x.Every < int64(time.Minute):
				return nil, errf(Invalid, "a snapshot each %s is more than one a minute", time.Duration(x.Every))
			case x.Keep < x.Every:
				return nil, errf(Invalid, "a snapshot each %s that is kept for %s would be gone before the next", time.Duration(x.Every), time.Duration(x.Keep))
			case x.Keep/x.Every > MaxSnapshots/2:
				return nil, errf(Invalid, "that rule would keep %d snapshots, more than %d", x.Keep/x.Every, MaxSnapshots/2)
			case slices.ContainsFunc(rules, func(y SnapRule) bool { return y.Every == x.Every }):
				return nil, errf(Invalid, "two rules for each %s", time.Duration(x.Every))
			}
			x.Last = 0
			for _, y := range b.Snaps.Rules {
				if y.Every == x.Every {
					x.Last = y.Last
				}
			}
			rules = append(rules, x)
		}
		b.Snaps.Rules = rules
	}
	t.in(b.ID)
	t.save(key(kBucket, []byte(b.Name)), b)
	return b, nil
}

// slot numbers the times that a rule divides time in. They begin at midnight
// where the clock is zone seconds before UTC, and weeks on a Monday.
func slot(at, every int64, zone int) int64 {
	const monday = 4 * 24 * int64(time.Hour) // the first one of Unix time
	return (at + int64(zone)*int64(time.Second) - monday) / every
}

// Due says whether a snapshot is to be made now.
func (r *SnapRule) Due(now int64, zone int) bool {
	return r.Last == 0 || slot(now, r.Every, zone) > slot(r.Last, r.Every, zone)
}

func takeSnapshot(t *tx, r *TakeSnapshot) (any, *Error) {
	t.snaps = true
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	if !ValidSnapshot(r.Name) {
		return nil, errf(Invalid, "%q can't be the name of a snapshot", r.Name)
	}
	if r.Keep < 0 || len(r.For) > 1000 {
		return nil, errf(Invalid, "snapshot")
	}
	if r.Lock && r.Keep == 0 {
		return nil, errf(Invalid, "a snapshot can only be locked for a time")
	}
	up, err := t.setSnaps(b, "")
	if err != nil {
		return nil, err
	}
	keep, locked := r.Keep, int64(0)
	if r.Lock {
		locked = keep
	}
	if r.Due {
		keep, locked = 0, 0
		for n := range b.Snaps.Rules {
			if x := &b.Snaps.Rules[n]; x.Due(t.now, r.Zone) {
				x.Last, keep = t.now, max(keep, x.Keep)
				if x.Lock {
					locked = max(locked, x.Keep)
				}
			}
		}
		if keep == 0 {
			return nil, errf(Changed, "no snapshot is due")
		}
	}
	name := r.Name
	for n := 2; ; n++ {
		if _, ok := t.get(snapKey(b.ID, name)); !ok {
			break
		}
		if !r.Due {
			return nil, errf(Exists, "bucket %s has a snapshot %s", b.Name, name)
		}
		name = r.Name + "-" + strconv.Itoa(n)
	}
	count := 0
	t.scan(snapKey(b.ID, ""), nil, false, func([]byte, []byte) bool { count++; return true })
	if count >= MaxSnapshots {
		return nil, errf(TooMany, "bucket %s has %d snapshots", b.Name, count)
	}
	from, ok := t.inode(b.Root)
	if !ok {
		return nil, errf(Internal, "bucket %s has no root", b.Name)
	}
	t.freeWithin(b.Root)
	i := &Inode{Ino: t.newIno(), Bucket: b.ID, Kind: Dir, Mode: from.Mode, UID: from.UID, GID: from.GID, Mtime: from.Mtime, Atime: from.Atime,
		Type: from.Type, Meta: from.Meta, Tags: from.Tags, ChunkSize: b.ChunkSize, Parent: up.Ino, Name: name, Snap: InSnapshot}
	t.changed(i)
	t.put(entryKey(up.Ino, name, true), be8(i.Ino))
	t.touch(up)
	t.beLike(i.Ino, &like{From: b.Root, Keep: true})
	s := &Snapshot{Ino: i.Ino, Bucket: b.ID, Name: name, At: t.now, For: r.For}
	if keep > 0 {
		s.Until = t.now + keep
	}
	if locked > 0 {
		s.Locked = t.now + locked
	}
	if v, ok := t.get(key(kCount, be8(uint64(b.ID)))); ok && len(v) == 16 {
		s.Files, s.Bytes = int64(be8u(v)), int64(be8u(v[8:]))
	}
	t.save(snapKey(b.ID, name), s)
	t.save(key(kBucket, []byte(b.Name)), b)
	return s, nil
}

func deleteSnapshot(t *tx, r *DeleteSnapshot) (any, *Error) {
	t.snaps = true
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	s, ok := load[Snapshot](t, snapKey(b.ID, r.Name))
	if !ok {
		return nil, errf(NoEntry, "bucket %s has no snapshot %s", b.Name, r.Name)
	}
	if r.Expired && (s.Until == 0 || s.Until > t.now) {
		return nil, errf(Changed, "snapshot %s is to be kept", r.Name)
	}
	if s.Locked > t.now {
		return nil, errf(Retained, "snapshot %s is locked until %s, and nobody can delete it before", r.Name, time.Unix(0, s.Locked).UTC().Format("2006-01-02 15:04 UTC"))
	}
	up, err := t.dir(b.Snaps.Dir)
	if err != nil {
		return nil, err
	}
	i, err := t.dir(s.Ino)
	if err != nil {
		return nil, err
	}
	t.del(snapKey(b.ID, r.Name))
	t.del(entryKey(up.Ino, r.Name, true))
	t.touch(up)
	t.drop(i)
	return nil, nil
}

// drop notes a folder of a snapshot, which has no name any more, to be dropped.
func (t *tx) drop(i *Inode) {
	i.Parent, i.Name = 0, ""
	t.changed(i)
	t.put(key(kDrop, be8(i.Ino)), nil)
}

// Dropping says whether anything is left of deleted snapshots.
func (v *View) Dropping() bool {
	some := false
	v.t.scan(key(kDrop), nil, false, func([]byte, []byte) bool { some = true; return false })
	return some
}

func dropSnapshots(t *tx, _ *DropSnapshots) (any, *Error) {
	t.snaps = true
	var todo []uint64
	t.scan(key(kDrop), nil, false, func(k, _ []byte) bool {
		todo = append(todo, be8u(k[1:]))
		return len(todo) < fillItems
	})
	items, pieces := fillItems, MaxPieces
	var u *uses
	did := false
	moved := map[uint64][]uint64{} // by what they are like since this entry, which a scan doesn't show
	for len(todo) > 0 && items > 0 && pieces > 0 {
		ino := todo[0]
		todo = todo[1:]
		d, ok := t.inode(ino)
		if !ok {
			return nil, errf(Internal, "folder %d of a deleted snapshot is missing", ino)
		}
		if u == nil {
			u = t.newUses(d.Bucket, nil, 0)
		} else if u.bucket != d.Bucket {
			continue
		}
		items--
		likers := slices.DeleteFunc(moved[ino], func(x uint64) bool { l, ok := t.like(x); return !ok || l.From != ino })
		t.scan(key(kLiked, be8(ino)), nil, false, func(k, _ []byte) bool {
			if l, ok := t.like(be8u(k[9:])); ok && l.From == ino {
				likers = append(likers, be8u(k[9:]))
			}
			return true
		})
		if l, ok := t.like(ino); ok {
			for _, x := range likers { // they are the same as what this one is like
				y, _ := t.like(x)
				t.relike(x, y, l.From)
				moved[l.From] = append(moved[l.From], x)
			}
			t.unlike(ino, l)
		} else if len(likers) > 0 {
			if did {
				continue // the next one says so
			}
			panic(unfilled{likers[0]})
		}
		all := true
		t.scan(key(kEntry, be8(ino)), nil, true, func(k, v []byte) bool {
			if items <= 0 || pieces <= 0 {
				all = false
				return false
			}
			items--
			i, ok := t.inode(be8u(v))
			if !ok {
				panic(storeError{errf(Internal, "folder %d names a missing file", ino)})
			}
			t.del(slices.Clone(k))
			switch i.Kind {
			case Dir:
				t.drop(i)
				todo = append(todo, i.Ino)
				return true
			case File:
				l, more := t.lastPieces(i.Ino, 0, pieces)
				pieces -= len(l)
				for _, p := range l {
					u.dropPiece(p)
					t.del(pieceKey(i.Ino, p.Idx))
				}
				if more { // the rest goes as that of any removed file
					i.Unlinked, i.Parent, i.Name = Removed+1, 0, ""
					t.changed(i)
					t.put(key(kRemoved, be8(i.Ino)), be8(0))
					return true
				}
				for _, l := range t.locks(i.Ino) {
					t.del(key(kSessLock, be8(l.Session), be8(i.Ino)))
				}
				t.del(key(kLock, be8(i.Ino)))
			}
			t.del(key(kInode, be8(i.Ino)))
			return true
		})
		did = true
		if all {
			t.in(d.Bucket)
			t.del(key(kInode, be8(ino)))
			t.del(key(kDrop, be8(ino)))
		}
	}
	if u != nil {
		return nil, u.finish()
	}
	return nil, nil
}

// ---- reading

// SnapshotsOf lists a bucket's snapshots, the oldest first.
func (v *View) SnapshotsOf(bucket uint32) []*Snapshot {
	var l []*Snapshot
	v.t.scan(snapKey(bucket, ""), nil, true, func(_, b []byte) bool { l = append(l, unpack[Snapshot](b)); return true })
	slices.SortStableFunc(l, func(a, b *Snapshot) int {
		switch {
		case a.At < b.At:
			return -1
		case a.At > b.At:
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return l
}

// SnapshotsNow says for which buckets one is due, and which are over.
func (v *View) SnapshotsNow(now int64, zone int) (due []string, over []DeleteSnapshot) {
	for _, b := range v.Buckets() {
		if slices.ContainsFunc(b.SnapRules(), func(r SnapRule) bool { return r.Due(now, zone) }) {
			due = append(due, b.Name)
		}
		if b.Snaps == nil {
			continue
		}
		for _, s := range v.SnapshotsOf(b.ID) {
			if s.Until != 0 && s.Until <= now {
				over = append(over, DeleteSnapshot{Bucket: b.Name, Name: s.Name, Expired: true})
			}
		}
	}
	return due, over
}

// Difference is a name that isn't the same in two snapshots. Of a folder, what
// is in it may differ as well: that is asked for by itself.
type Difference struct {
	Name string `msgpack:"n"`
	Old  Kind   `msgpack:"o,omitempty"` // 0: it wasn't there
	New  *Inode `msgpack:"i,omitempty"` // nil: it isn't there any more. Its numbers mean nothing
	// Within says that something in a folder may differ, and Attrs that what is
	// known of it or of a file does. Of a file, Pieces are those that differ, if
	// they are at most MaxPieces: else and if it is new it is All.
	Within bool     `msgpack:"w,omitempty"`
	Attrs  bool     `msgpack:"a,omitempty"`
	All    bool     `msgpack:"l,omitempty"`
	Pieces []uint64 `msgpack:"p,omitempty"`
}

// Differences is some of those of one folder.
type Differences struct {
	List []Difference `msgpack:"l"`
	// After is where to go on, "" if that was all.
	After string `msgpack:"a,omitempty"`
	// Itself is the folder.
	Itself *Inode `msgpack:"i,omitempty"`
}

// content is the folder that has what is in this one. While it is unfilled, that
// is what it is like.
func (t *tx) content(dir uint64) uint64 {
	for {
		l, ok := t.like(dir)
		if !ok || l.UID != nil || l.GID != nil {
			return dir
		}
		dir = l.From
	}
}

// inSnapshot finds a folder by its path in a snapshot, or what has its content.
func (v *View) inSnapshot(bucket, name, path string) (at uint64, i *Inode, err error) {
	b, ok := v.t.bucket(bucket)
	if !ok {
		return 0, nil, errf(NoBucket, "%s", bucket)
	}
	s, ok := load[Snapshot](v.t, snapKey(b.ID, name))
	if !ok {
		return 0, nil, errf(NoEntry, "bucket %s has no snapshot %s", bucket, name)
	}
	at = v.t.content(s.Ino)
	i, _ = v.t.inode(s.Ino)
	for _, n := range strings.Split(path, "/") {
		if n == "" {
			continue
		}
		if i, ok = v.t.lookup(at, n); !ok || i.Kind != Dir || i.Snap == Snapshots {
			return 0, nil, errf(NoEntry, "%s", path)
		}
		at = v.t.content(i.Ino)
	}
	return at, i, nil
}

const maxDifferences = 1000

// Differences compares a folder in two snapshots of a bucket, without filling
// anything. With old "" all in the new one is new.
func (v *View) Differences(q *QDifferences) (*Differences, error) {
	at, itself, err := v.inSnapshot(q.Bucket, q.New, q.Path)
	if err != nil {
		return nil, err
	}
	out := &Differences{Itself: itself}
	was := uint64(0)
	if q.Old != "" {
		if was, _, err = v.inSnapshot(q.Bucket, q.Old, q.Path); err != nil && CodeOf(err) != NoEntry {
			return nil, err
		}
		if _, ok := load[Snapshot](v.t, snapKey(itself.Bucket, q.Old)); !ok {
			return nil, err
		}
	}
	if was == at {
		return out, nil
	}
	// Both are read in the order of their keys. A folder's ends in "/", so a file
	// that became a folder is one gone and one new, in either order.
	type item struct {
		key string
		ino uint64
	}
	read := func(dir uint64) func() *item {
		if dir == 0 {
			return func() *item { return nil }
		}
		var l []item
		after, end := q.After, false
		return func() *item {
			if len(l) == 0 && !end {
				v.entries(dir, after, func(k string, child uint64) bool { l = append(l, item{k, child}); return len(l) < 500 })
				if end = len(l) < 500; len(l) > 0 {
					after = l[len(l)-1].key
				}
			}
			if len(l) == 0 {
				return nil
			}
			x := l[0]
			l = l[1:]
			return &x
		}
	}
	olds, news := read(was), read(at)
	budget := 20 * maxDifferences // of what is looked at
	pieces := MaxPieces
	for o, n := olds(), news(); o != nil || n != nil; {
		if budget--; budget <= 0 || len(out.List) >= maxDifferences || pieces <= 0 {
			break
		}
		switch {
		case n == nil || o != nil && o.key < n.key:
			i, ok := v.t.inode(o.ino)
			if !ok {
				return nil, errf(Internal, "folder %d names a missing file", was)
			}
			out.List = append(out.List, Difference{Name: strings.TrimSuffix(o.key, "/"), Old: i.Kind})
			out.After = o.key
			o = olds()
		case o == nil || n.key < o.key:
			i, ok := v.t.inode(n.ino)
			if !ok {
				return nil, errf(Internal, "folder %d names a missing file", at)
			}
			d := Difference{Name: strings.TrimSuffix(n.key, "/"), New: i, Attrs: true, Within: i.Kind == Dir, All: i.Kind == File}
			d.New.Name = d.Name
			out.List = append(out.List, d)
			out.After = n.key
			n = news()
		default:
			if o.ino != n.ino {
				d, used, err := v.differ(o.ino, n.ino)
				if err != nil {
					return nil, err
				}
				pieces -= used
				if d != nil {
					d.Name = strings.TrimSuffix(n.key, "/")
					d.New.Name = d.Name
					out.List = append(out.List, *d)
				}
			}
			out.After = n.key
			o, n = olds(), news()
		}
		if o == nil && n == nil {
			out.After = ""
		}
	}
	return out, nil
}

// differ compares two with the same name, both folders or neither.
func (v *View) differ(old, new uint64) (*Difference, int, error) {
	a, ok := v.t.inode(old)
	b, ok2 := v.t.inode(new)
	if !ok || !ok2 {
		return nil, 0, errf(Internal, "file %d or %d is missing", old, new)
	}
	d := &Difference{Old: a.Kind, New: b, Attrs: a.Kind != b.Kind || a.Mode != b.Mode || a.UID != b.UID || a.GID != b.GID || a.Mtime != b.Mtime || a.Size != b.Size || a.Target != b.Target || a.Rdev != b.Rdev || a.Type != b.Type || !sameMeta(a.Meta, b.Meta)}
	used := 0
	switch {
	case b.Kind == Dir:
		d.Within = v.t.content(old) != v.t.content(new)
	case b.Kind == File && a.Kind != File:
		d.All = true
	case b.Kind == File:
		d.Pieces, d.All, used = v.differing(old, new)
	}
	if !d.Attrs && !d.Within && !d.All && len(d.Pieces) == 0 {
		return nil, used, nil
	}
	return d, used, nil
}

func sameMeta(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || v != w {
			return false
		}
	}
	return true
}

// differing compares the pieces of two files.
func (v *View) differing(old, new uint64) (l []uint64, all bool, used int) {
	a, b := v.t.iter(key(kPiece, be8(old))), v.t.iter(key(kPiece, be8(new)))
	defer closeIter(a)
	defer closeIter(b)
	for x, y := a.First(), b.First(); x || y; {
		used++
		var i, j uint64 = 1<<64 - 1, 1<<64 - 1
		if x {
			i = be8u(a.Key()[9:])
		}
		if y {
			j = be8u(b.Key()[9:])
		}
		if i != j || string(a.Value()) != string(b.Value()) {
			if l = append(l, min(i, j)); len(l) > MaxPieces {
				return nil, true, used
			}
		}
		if i <= j {
			x = a.Next()
		}
		if j <= i {
			y = b.Next()
		}
	}
	return l, false, used
}

// checkSnapshots is a part of Check.
func (v *View) checkSnapshots(bad func(*Error)) {
	kept := uint64(0)
	v.t.scan(key(kLike), nil, true, func(k, b []byte) bool {
		if unpack[like](b).Keep {
			kept++
		}
		if i, ok := v.t.inode(be8u(k[1:])); ok && (i.Snap != 0) != unpack[like](b).Keep {
			bad(errf(Internal, "unfilled folder %d is kept or not, but of a snapshot %d", i.Ino, i.Snap))
		}
		return true
	})
	if kept != v.t.info.Kept {
		bad(errf(Internal, "%d folders of snapshots are unfilled, and %d are recorded", kept, v.t.info.Kept))
	}
	for _, b := range v.Buckets() {
		if b.Snaps == nil || b.Snaps.Dir == 0 {
			continue
		}
		if i, ok := v.t.snapshots(b.Root, b.Snaps.Folder); !ok || i.Ino != b.Snaps.Dir || i.Snap != Snapshots {
			bad(errf(Internal, "bucket %s doesn't have its folder of snapshots", b.Name))
		}
		n := 0
		for _, s := range v.SnapshotsOf(b.ID) {
			n++
			if i, ok := v.t.lookup(b.Snaps.Dir, s.Name); !ok || i.Ino != s.Ino || i.Snap != InSnapshot {
				bad(errf(Internal, "snapshot %s of bucket %s is missing", s.Name, b.Name))
			}
		}
		v.t.scan(key(kEntry, be8(b.Snaps.Dir)), nil, false, func([]byte, []byte) bool { n--; return true })
		if n != 0 {
			bad(errf(Internal, "bucket %s has %d snapshots less than are recorded", b.Name, n))
		}
	}
}
