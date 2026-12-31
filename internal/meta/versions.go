package meta

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// A bucket can keep the versions of its objects that S3 replaces and deletes.
//
// The one that counts is in its folder like any file. The older ones have no name
// in any folder, so listings, mounts, snapshots, clones and "sennit send" don't
// see them and cost what they did. They have records of their own, by bucket and
// path, the newest first. The file itself stays as it is: its pieces go on using
// their chunks until the version is deleted, and then it goes as any removed file
// does. Where a delete marker is the newest there is no file in the folder.
//
// What S3 calls "null" is a version without an id: files from before versioning
// was switched on, or put while it was suspended, and what a mount made. A mount
// changes files in place and removes them, and none of that is kept. A version's
// id always means the same content, so a file loses its id when a mount changes
// it or gives it another name.
//
// Folders and symbolic links have no versions, nor have files with several names:
// what S3 replaces of such a file is still there under the others.

// Whether a bucket keeps versions.
const (
	Unversioned uint8 = iota // and never did
	Versioned
	Suspended // those that there are stay
)

const (
	kVersion     = 'v' // bucket id8 path 0 ^position8 -> Version
	kNullVersion = 'V' // bucket id8 path -> position8 of the one that is "null"
	kOldCount    = 'o' // bucket id8 -> versions8 bytes8, without those in folders
)

// NullVersion is the id of a version that has none.
const NullVersion = "null"

// Version is one that isn't in its folder. Its position is its id, and says which
// are newer: it comes from the log's time.
type Version struct {
	Ino uint64 `msgpack:"i,omitempty"` // 0 for a delete marker
	// Null has it called "null", unless the file in the folder is that by now, as a
	// mount changed it. One at most of a path is.
	Null bool `msgpack:"n,omitempty"`
	// At is since when it isn't the newest, and of a marker when it was made.
	At int64 `msgpack:"a"`
}

// VersionID is how a position is written.
func VersionID(at uint64) string { return fmt.Sprintf("%016x", at) }

func (v *Version) id(at uint64) string {
	if v.Null {
		return NullVersion
	}
	return VersionID(at)
}

// VersionID is the file's own id.
func (i *Inode) VersionID() string {
	if i.Ver == 0 {
		return NullVersion
	}
	return VersionID(i.Ver)
}

func parseVersion(id string) (uint64, bool) {
	n, err := strconv.ParseUint(id, 16, 64)
	return n, err == nil && len(id) == 16 && VersionID(n) == id
}

// ValidVersion says whether an id can be one.
func ValidVersion(id string) bool { _, ok := parseVersion(id); return ok || id == NullVersion }

func versionsKey(bucket uint32, path string) []byte {
	return key(kVersion, be8(uint64(bucket)), []byte(path), []byte{0})
}

func versionKey(bucket uint32, path string, at uint64) []byte {
	return append(versionsKey(bucket, path), be8(^at)...)
}

func nullKey(bucket uint32, path string) []byte {
	return key(kNullVersion, be8(uint64(bucket)), []byte(path))
}

// ofVersion takes such a key apart.
func ofVersion(k []byte) (path string, at uint64) {
	return string(k[9 : len(k)-9]), ^be8u(k[len(k)-8:])
}

// first finds the first key with a prefix from start on, with what this entry has
// changed.
func (t *tx) first(prefix, start []byte) (k, v []byte) {
	t.scanStored(prefix, start, true, func(x, y []byte) bool {
		if _, ok := t.dirty[string(x)]; ok {
			return true
		}
		k, v = x, y
		return false
	})
	for x, y := range t.dirty { // any order: the least is wanted
		if y != nil && strings.HasPrefix(x, string(prefix)) && x >= string(start) && (k == nil || x < string(k)) {
			k, v = []byte(x), y
		}
	}
	return k, bytes.Clone(v)
}

// newest is the newest version of a path that isn't in its folder, nil for none.
func (t *tx) newest(bucket uint32, path string) (uint64, *Version) {
	return t.older(bucket, path, 1<<64-1)
}

// older is the newest at or before a position.
func (t *tx) older(bucket uint32, path string, at uint64) (uint64, *Version) {
	k, v := t.first(versionsKey(bucket, path), versionKey(bucket, path, at))
	if k == nil {
		return 0, nil
	}
	_, at = ofVersion(k)
	return at, unpack[Version](v)
}

// newVersion is a position after all others there ever were. After a rescue the
// log's time goes on, so those given since the copy was made aren't given again.
func (t *tx) newVersion() uint64 {
	t.info.LastVersion = max(t.info.LastVersion+1, uint64(t.now))
	return t.info.LastVersion
}

func (t *tx) countOld(bucket uint32, n, size int64) {
	k := key(kOldCount, be8(uint64(bucket)))
	has, bytes := t.oldCount(bucket)
	if has+n == 0 {
		t.del(k)
		return
	}
	t.put(k, append(be8(uint64(has+n)), be8(uint64(bytes+size))...))
}

func (t *tx) oldCount(bucket uint32) (n, bytes int64) {
	if v, _ := t.get(key(kOldCount, be8(uint64(bucket)))); len(v) == 16 {
		return int64(be8u(v)), int64(be8u(v[8:]))
	}
	return 0, 0
}

// record adds a version. If it is to be "null", what was so far gets an id.
func (t *tx) record(bucket uint32, path string, at uint64, v *Version, size uint64) {
	if v.Null {
		if x, ok := t.get(nullKey(bucket, path)); ok {
			k := versionKey(bucket, path, be8u(x))
			if old, ok := load[Version](t, k); ok {
				old.Null = false
				t.save(k, old)
			}
		}
		t.put(nullKey(bucket, path), be8(at))
	}
	t.save(versionKey(bucket, path, at), v)
	t.countOld(bucket, 1, int64(size))
}

// forget takes a version's record away, and nothing else.
func (t *tx) forget(bucket uint32, path string, at uint64, v *Version, size uint64) {
	t.del(versionKey(bucket, path, at))
	if v.Null {
		t.del(nullKey(bucket, path))
	}
	t.countOld(bucket, -1, -int64(size))
}

// keepable says whether a file becomes a version when S3 puts another in its place.
func (b *Bucket) keepable(i *Inode) bool {
	return i.Kind == File && i.Links == 0 && (b.Versioning == Versioned || b.Versioning == Suspended && i.Ver != 0)
}

// keep is unlink for a file that becomes an older version.
func (t *tx) keep(b *Bucket, path string, parent *Inode, name string, i *Inode) {
	t.guard(i)
	t.free(i.Ino)
	t.del(entryKey(parent.Ino, name, false))
	t.touch(parent)
	t.count(i.Bucket, -1, -int64(i.Size))
	at := i.Ver
	// One that came here with a folder that got another name can be older than
	// what was here before. It is the newest here all the same.
	if n, v := t.newest(b.ID, path); at == 0 || v != nil && n >= at {
		at = t.newVersion()
	}
	t.record(b.ID, path, at, &Version{Ino: i.Ino, Null: i.Ver == 0, At: t.now}, i.Size)
	i.ETag = i.Tag() // which would change with it
	i.Unlinked, i.Parent, i.Name = Kept, 0, path
	t.changed(i)
}

// replace takes a file out of its folder as S3 replaces and deletes: it is kept if
// the bucket keeps versions.
func (t *tx) replace(b *Bucket, path string, parent *Inode, name string, i *Inode) {
	if b.keepable(i) {
		t.keep(b, path, parent, name, i)
	} else {
		t.unlink(parent, name, i)
	}
}

// dropNull deletes the version "null" that isn't in its folder: while versioning
// is suspended, what is put or deleted takes its place.
func (t *tx) dropNull(b *Bucket, path string) {
	x, ok := t.get(nullKey(b.ID, path))
	if !ok {
		return
	}
	at := be8u(x)
	v, ok := load[Version](t, versionKey(b.ID, path, at))
	if !ok {
		panic(storeError{errf(Internal, "bucket %s has no version %d of %q", b.Name, at, path)})
	}
	t.dropVersion(b, path, at, v, t.fileOf(v))
}

// dropVersion deletes one, with its file if it has one. The caller has seen whether
// that may be: a locked one is refused by removed.
func (t *tx) dropVersion(b *Bucket, path string, at uint64, v *Version, i *Inode) {
	size := uint64(0)
	if i != nil {
		size = i.Size
		t.removed(i)
	}
	t.forget(b.ID, path, at, v, size)
}

// fileOf is a version's file, nil for a delete marker.
func (t *tx) fileOf(v *Version) *Inode {
	if v.Ino == 0 {
		return nil
	}
	return t.kept(v)
}

// kept is the file of a version that isn't a delete marker.
func (t *tx) kept(v *Version) *Inode {
	i, ok := t.inode(v.Ino)
	if !ok || i.Unlinked != Kept {
		panic(storeError{errf(Internal, "a version's file %d is missing", v.Ino)})
	}
	return i
}

// mark puts a delete marker on a path.
func (t *tx) mark(b *Bucket, path string) string {
	v := &Version{Null: b.Versioning == Suspended, At: t.now}
	if v.Null {
		t.dropNull(b, path)
	}
	at := t.newVersion()
	t.record(b.ID, path, at, v, 0)
	return v.id(at)
}

// restore puts the newest version back in its folder, if there is no file and no
// marker newer than it. Where a folder has its name by now, or a file that of a
// folder above it, it stays what it is: an older version.
func (t *tx) restore(b *Bucket, path string) {
	at, v := t.newest(b.ID, path)
	if v == nil || v.Ino == 0 {
		return
	}
	names, _, err := SplitPath(path)
	p, ok := t.inode(b.Root)
	if err != nil || !ok {
		return
	}
	var missing []string
	for k, n := range names {
		next, ok := t.lookup(p.Ino, n)
		last := k == len(names)-1
		if ok && (last || next.Kind != Dir) {
			return
		}
		if !ok {
			missing = names[k : len(names)-1]
			break
		}
		p = next
	}
	for _, n := range missing {
		next := &Inode{Ino: t.newIno(), Bucket: b.ID, Kind: Dir, Mode: b.DirMode | p.Mode&02000, UID: p.UID, GID: p.GID, Mtime: t.now, Implicit: true, ChunkSize: b.ChunkSize}
		t.link(p, n, next)
		t.changed(next)
		p = next
	}
	i := t.kept(v)
	t.forget(b.ID, path, at, v, i.Size)
	if i.Ver = at; v.Null {
		i.Ver = 0
	}
	t.link(p, names[len(names)-1], i)
	t.changed(i)
}

// pathOf is the path of a name in a folder.
func (t *tx) pathOf(p *Inode, name string) string {
	for p.Parent != 0 {
		name = p.Name + "/" + name
		up, ok := t.inode(p.Parent)
		if !ok {
			panic(storeError{errf(Internal, "folder %d has no parent", p.Ino)})
		}
		p = up
	}
	return name
}

// walk goes along a path as far as there is something. i is nil if that isn't the
// whole path, and above are the folders that there are.
func (t *tx) walk(b *Bucket, names []string) (above []*Inode, i *Inode) {
	i, ok := t.inode(b.Root)
	if !ok {
		panic(storeError{errf(Internal, "bucket %s has no root", b.Name)})
	}
	for _, n := range names {
		if i.Kind != Dir {
			return above, nil
		}
		above = append(above, i)
		if i, ok = t.lookup(i.Ino, n); !ok {
			return above, nil
		}
	}
	return above, i
}

// found is a version that was asked for.
type found struct {
	path  string
	names []string
	above []*Inode // the folders that there are on its way
	i     *Inode   // nil for a delete marker
	at    uint64   // of one that isn't in its folder, else 0
	v     *Version
	id    string
}

// version finds one by its id, "" being the newest. It is nil if there is none.
func (t *tx) version(b *Bucket, path, id string) (*found, *Error) {
	names, isDir, err := SplitPath(path)
	if err != nil {
		return nil, err
	}
	f := &found{path: path, names: names}
	var cur *Inode
	f.above, cur = t.walk(b, names)
	if isDir {
		if cur == nil || cur.Kind != Dir || cur.Implicit || id != "" && id != NullVersion {
			return nil, nil
		}
		f.i, f.id = cur, NullVersion
		return f, nil
	}
	if cur != nil && cur.Kind == File && (id == "" || id == cur.VersionID()) {
		f.i, f.id = cur, cur.VersionID()
		return f, nil
	}
	if b.Versioning == Unversioned {
		return nil, nil
	}
	switch id {
	case "":
		if cur != nil {
			return nil, nil
		}
		f.at, f.v = t.newest(b.ID, path)
	case NullVersion:
		if x, ok := t.get(nullKey(b.ID, path)); ok {
			f.at = be8u(x)
		}
	default:
		f.at, _ = parseVersion(id)
	}
	if f.v == nil && f.at != 0 {
		f.v, _ = load[Version](t, versionKey(b.ID, path, f.at))
	}
	if f.v == nil {
		return nil, nil
	}
	if f.id = id; id == "" {
		f.id = f.v.id(f.at)
	}
	f.i = t.fileOf(f.v)
	return f, nil
}

// may says whether somebody may read a version, or delete it. The folders on its
// way decide, as far as they are there, and for reading the version's own mode.
func (f *found) may(by *Who, need uint32) bool {
	if by.free() {
		return true
	}
	for _, d := range f.above {
		if !by.May(d, MayExec) {
			return false
		}
	}
	d := f.above[len(f.above)-1]
	if need&MayWrite == 0 {
		return f.i == nil || by.May(f.i, need)
	}
	if f.i == nil {
		return by.May(d, MayWrite|MayExec)
	}
	return by.mayTake(d, f.i)
}

// Gone is what became of an object that S3 deleted, in a bucket with versions.
type Gone struct {
	Version string `msgpack:"v"` // that was deleted, or the marker's
	Marker  bool   `msgpack:"m,omitempty"`
}

// removeKeeping deletes an object as S3 does in a bucket with versions: what there
// is stays as an older version, under a delete marker.
func removeKeeping(t *tx, b *Bucket, r *RemoveObject, by *Who, names []string) (any, *Error) {
	above, i := t.walk(b, names)
	switch {
	case i != nil && i.Kind != File && i.Kind != Dir: // S3 doesn't see it
		return nil, nil
	case i != nil && i.Kind == Dir:
		i = nil
	}
	f := &found{path: r.Path, names: names, above: above, i: i}
	switch {
	case !f.may(by, MayWrite):
		return nil, errf(Denied, "%s", r.Path)
	case r.IfMatch != "" && i == nil:
		return nil, errf(NoEntry, "%s", r.Path)
	case r.IfMatch != "" && i.Tag() != r.IfMatch:
		return nil, errf(Changed, "%s", r.Path)
	}
	t.guard(above[len(above)-1])
	if i != nil {
		t.replace(b, r.Path, above[len(above)-1], names[len(names)-1], i)
	}
	id := t.mark(b, r.Path)
	if i != nil {
		t.tidy(by, above, names)
	}
	return &Gone{Version: id, Marker: true}, nil
}

// removeVersion deletes one version for good.
func removeVersion(t *tx, b *Bucket, r *RemoveObject) (any, *Error) {
	by, err := b.For(r.By)
	if err != nil {
		return nil, err
	}
	if !ValidVersion(r.Version) {
		return nil, errf(Invalid, "version id %q", r.Version)
	}
	f, err := t.version(b, r.Path, r.Version)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return &Gone{Version: r.Version}, nil
	}
	if f.i != nil && f.i.Kind == Dir {
		x := *r
		x.Version = ""
		_, err := removeObject(t, &x)
		return &Gone{Version: NullVersion}, err
	}
	if !f.may(by, MayWrite) {
		return nil, errf(Denied, "%s", r.Path)
	}
	if r.IfMatch != "" && (f.i == nil || f.i.Tag() != r.IfMatch) {
		return nil, errf(Changed, "%s", r.Path)
	}
	if f.i != nil {
		if err := t.unlock(f.i, r.Bypass); err != nil {
			return nil, err
		}
	}
	out := &Gone{Version: f.id, Marker: f.i == nil}
	if f.v == nil {
		t.unlink(f.above[len(f.above)-1], f.names[len(f.names)-1], f.i)
	} else {
		t.dropVersion(b, r.Path, f.at, f.v, f.i)
		if n := len(f.names); len(f.above) == n {
			if _, ok := t.lookup(f.above[n-1].Ino, f.names[n-1]); ok {
				return out, nil // it wasn't the newest
			}
		}
		if n, v := t.newest(b.ID, r.Path); v != nil && n > f.at || f.i != nil {
			// Either a marker is newer, or it was the newest without being in its
			// folder. Then somebody took it out of there, and that stays so.
			return out, nil
		}
	}
	t.restore(b, r.Path)
	if f.v == nil {
		t.tidy(by, f.above, f.names)
	}
	return out, nil
}

// tidy removes the folders on a path that were only there for an object.
func (t *tx) tidy(by *Who, above []*Inode, names []string) {
	for k := len(above) - 1; k > 0; k-- {
		d, ok := t.inode(above[k].Ino)
		if !ok || !d.Implicit || !t.emptyDir(d.Ino) || !by.mayTake(above[k-1], d) {
			return
		}
		up, _ := t.inode(above[k-1].Ino)
		t.unlink(up, names[k-1], d)
	}
}

// MaxVersions is how many one DropVersions looks at.
const MaxVersions = 500

// dropVersions deletes older versions and markers. What is in folders stays, and
// nothing comes back: that a marker is gone is only seen in listings.
func dropVersions(t *tx, r *DropVersions) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	out := &VersionsDropped{}
	prefix := key(kVersion, be8(uint64(b.ID)), []byte(r.Prefix))
	start := prefix
	if len(r.After) > 0 {
		start = append(key(kVersion, be8(uint64(b.ID)), r.After), 0)
	}
	n := 0
	t.scanStored(prefix, start, true, func(k, x []byte) bool {
		if n++; n > MaxVersions {
			out.More = true
			return false
		}
		out.After = bytes.Clone(k[9:])
		path, at := ofVersion(k)
		v := unpack[Version](x)
		i := t.fileOf(v)
		if i != nil && i.Lock.held(t.now) {
			out.Locked++
			return true
		}
		t.dropVersion(b, path, at, v, i)
		out.Deleted++
		return true
	})
	return out, nil
}

// ---- reading

// AVersion is one version of an object, as it is listed.
type AVersion struct {
	Path   string `msgpack:"p"`
	ID     string `msgpack:"i"`
	Latest bool   `msgpack:"l,omitempty"`
	Marker bool   `msgpack:"d,omitempty"`
	Size   uint64 `msgpack:"s,omitempty"`
	Mtime  int64  `msgpack:"t"`
	Tag    string `msgpack:"e,omitempty"`
}

type VersionList struct {
	Versions []AVersion `msgpack:"v"`
	Prefixes []string   `msgpack:"p"`
	// NextPath and NextID are where to go on after, "" at the end.
	NextPath string `msgpack:"n,omitempty"`
	NextID   string `msgpack:"ni,omitempty"`
}

// FoundVersion is the answer about one version. Inode is nil for a marker.
type FoundVersion struct {
	Inode *Inode `msgpack:"i"`
	ID    string `msgpack:"v"`
	At    int64  `msgpack:"t"` // of a marker
}

// Version finds one, or the newest for "". That can be one that isn't in its
// folder, if a mount took it out of there: only a marker says that it was deleted.
func (v *View) Version(q *QVersion) (*FoundVersion, error) {
	b, ok := v.t.bucket(q.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", q.Bucket)
	}
	by, err := b.For(q.By)
	if err != nil {
		return nil, err
	}
	if q.ID != "" && !ValidVersion(q.ID) {
		return nil, errf(Invalid, "version id %q", q.ID)
	}
	f, err := v.t.version(b, q.Path, q.ID)
	if err != nil || f == nil {
		return nil, errf(NoEntry, "%s", q.Path)
	}
	if !f.may(by, q.Need) {
		return nil, errf(Denied, "%s", q.Path)
	}
	out := &FoundVersion{ID: f.id, Inode: f.i}
	if f.v != nil {
		out.At = f.v.At
	}
	if f.i != nil {
		v.t.shows(f.i.Ino)
	}
	return out, nil
}

// Versions lists the versions of objects by path, the newest first, from after a
// version on, or after all those of a path if there is no id. With delimiter "/"
// it lists one level.
func (v *View) Versions(q *QVersions) (*VersionList, error) {
	t := v.t
	b, ok := t.bucket(q.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", q.Bucket)
	}
	by, e := b.For(q.By)
	if e != nil {
		return nil, e
	}
	if q.Delimiter != "" && q.Delimiter != "/" {
		return nil, errf(Invalid, "delimiter %q", q.Delimiter)
	}
	out := &VersionList{}
	if q.Max <= 0 {
		return out, nil
	}
	full := func() bool { return len(out.Versions)+len(out.Prefixes) >= q.Max }
	// The path begins a level that is listed as one.
	level := func(path string) (string, bool) {
		if q.Delimiter == "" || !strings.HasPrefix(path, q.Prefix) {
			return "", false
		}
		n := strings.IndexByte(path[len(q.Prefix):], '/')
		if n < 0 || len(q.Prefix)+n+1 == len(path) && path == q.Prefix {
			return "", false
		}
		return path[:len(q.Prefix)+n+1], true
	}

	// What is in folders, a page at a time, in the order of paths.
	var page []Object
	var levels []string
	onward, more := q.AfterPath, true
	fetch := func() error {
		for len(page) == 0 && len(levels) == 0 && more {
			l, err := v.list(q.Bucket, q.Prefix, q.Delimiter, onward, q.Max, q.By)
			if err != nil {
				return err
			}
			for _, o := range l.Objects {
				if strings.HasPrefix(o.Path, q.Prefix) {
					page = append(page, o)
				}
			}
			levels, onward, more = l.Prefixes, l.Next, l.Next != ""
		}
		return nil
	}

	// And the older ones, one at a time.
	reach := map[string]bool{} // of folders, for who is held to owner and mode
	reaches := func(path string) bool {
		n := strings.LastIndexByte(path, '/')
		if by.free() {
			return true
		}
		dir := path[:max(n, 0)]
		may, known := reach[dir]
		if !known {
			may = true
			var names []string
			if dir != "" {
				names = strings.Split(dir, "/")
			}
			above, i := t.walk(b, names)
			if i != nil {
				above = append(above, i)
			}
			for _, d := range above {
				may = may && (d.Kind != Dir || by.May(d, MayRead|MayExec))
			}
			reach[dir] = may
		}
		return may
	}
	all := key(kVersion, be8(uint64(b.ID)))
	within := append(bytes.Clone(all), q.Prefix...)
	start := bytes.Clone(within)
	last := "" // the path that the newest of was passed
	if q.AfterPath != "" {
		from := after(versionsKey(b.ID, q.AfterPath))
		if q.AfterID != "" {
			at := uint64(0)
			if q.AfterID == NullVersion {
				// If the one in the folder is "null" now, all of the others follow it.
				at = 1<<64 - 1
				if x, ok := t.get(nullKey(b.ID, q.AfterPath)); ok {
					if _, i := t.walkTo(b, q.AfterPath); i == nil || i.Ver != 0 {
						at = be8u(x) - 1
					}
				}
			} else if n, ok := parseVersion(q.AfterID); ok && n > 0 {
				at = n - 1
			} else {
				return nil, errf(Invalid, "version id %q", q.AfterID)
			}
			from, last = versionKey(b.ID, q.AfterPath, at), q.AfterPath
		} else if q.Delimiter != "" && strings.HasSuffix(q.AfterPath, "/") && q.AfterPath != q.Prefix {
			from = after(append(bytes.Clone(all), q.AfterPath...))
		}
		if bytes.Compare(from, start) > 0 {
			start = from
		}
	}
	type older struct {
		path string
		at   uint64
		v    *Version
	}
	var next *older
	step := func() {
		for next == nil && start != nil {
			k, x := t.first(within, start)
			if k == nil {
				start = nil
				return
			}
			path, at := ofVersion(k)
			start = append(bytes.Clone(k), 0)
			if reaches(path) {
				next = &older{path, at, unpack[Version](x)}
			}
		}
	}

	place := func(path, id string) { out.NextPath, out.NextID = path, id }
	for {
		if err := fetch(); err != nil {
			return nil, err
		}
		step()
		// The least of the three. A path in a folder comes before its older versions.
		path, what := "", 0
		if len(page) > 0 {
			path, what = page[0].Path, 1
		}
		if len(levels) > 0 && (what == 0 || levels[0] < path) {
			path, what = levels[0], 2
		}
		if next != nil {
			p := next.path
			l, is := level(p)
			if is {
				p = l
			}
			if what == 0 || p < path || is && p == path {
				if path, what = p, 3; is {
					what = 4
				}
			}
		}
		if what == 0 {
			place("", "")
			return out, nil
		}
		if full() {
			return out, nil
		}
		switch what {
		case 1:
			o := page[0]
			page = page[1:]
			id := NullVersion
			if o.Ver != 0 {
				id = VersionID(o.Ver)
			}
			out.Versions = append(out.Versions, AVersion{Path: o.Path, ID: id, Latest: true, Size: o.Size, Mtime: o.Mtime, Tag: o.Tag})
			last = o.Path
			place(o.Path, id)
		case 2, 4:
			if len(levels) > 0 && levels[0] == path {
				levels = levels[1:]
			}
			out.Prefixes = append(out.Prefixes, path)
			if next != nil && strings.HasPrefix(next.path, path) {
				next, start = nil, after(append(bytes.Clone(all), path...))
			}
			place(path, "")
		case 3:
			id := next.v.id(next.at)
			if next.v.Null {
				if _, i := t.walkTo(b, next.path); i != nil && i.Ver == 0 {
					id = VersionID(next.at)
				}
			}
			x := AVersion{Path: next.path, ID: id, Marker: next.v.Ino == 0, Mtime: next.v.At}
			// Only a marker can be the newest without being in the folder.
			x.Latest = x.Marker && last != next.path
			if !x.Marker {
				i := t.kept(next.v)
				x.Size, x.Mtime, x.Tag = i.Size, i.Mtime, i.Tag()
			}
			out.Versions = append(out.Versions, x)
			last, next = next.path, nil
			place(x.Path, x.ID)
		}
	}
}

// walkTo is walk for a file's path.
func (t *tx) walkTo(b *Bucket, path string) ([]*Inode, *Inode) {
	names, isDir, err := SplitPath(path)
	if err != nil || isDir {
		return nil, nil
	}
	above, i := t.walk(b, names)
	if i != nil && i.Kind != File {
		i = nil
	}
	return above, i
}

// checkVersions is the part of Check that is about them.
func (v *View) checkVersions(bad func(*Error)) {
	t := v.t
	type sum struct{ n, bytes int64 }
	sums, files := map[uint32]sum{}, map[uint64]bool{}
	nulls := 0
	t.scan(key(kVersion), nil, true, func(k, x []byte) bool {
		b := uint32(be8u(k[1:]))
		path, at := ofVersion(k)
		r := unpack[Version](x)
		s := sums[b]
		s.n++
		if _, ok := t.bucketByID(b); !ok {
			bad(errf(Internal, "version %d of %q is in missing bucket %d", at, path, b))
		}
		if r.Ino != 0 {
			i, ok := t.inode(r.Ino)
			switch {
			case !ok:
				bad(errf(Internal, "version %d of %q has no file", at, path))
			case i.Unlinked != Kept || i.Bucket != b || i.Name != path || i.Parent != 0 || i.Links != 0 || files[i.Ino]:
				bad(errf(Internal, "version %d of %q has file %d, which isn't its own", at, path, i.Ino))
			default:
				s.bytes += int64(i.Size)
			}
			files[r.Ino] = true
		}
		sums[b] = s
		if n, ok := t.get(nullKey(b, path)); r.Null {
			if nulls++; !ok || be8u(n) != at {
				bad(errf(Internal, "version %d of %q is null, and that isn't noted", at, path))
			}
		}
		return true
	})
	t.scan(key(kNullVersion), nil, false, func(_, _ []byte) bool { nulls--; return true })
	if nulls != 0 {
		bad(errf(Internal, "%d more versions are null than are noted", nulls))
	}
	for _, i := range all[Inode](v, kInode) {
		if (i.Unlinked == Kept) != files[i.Ino] {
			bad(errf(Internal, "file %d is no version that is recorded", i.Ino))
		}
		if i.Unlinked == 0 && i.Lock != nil && i.Links != 0 {
			bad(errf(Internal, "file %d has a lock and %d names", i.Ino, i.Links+1))
		}
	}
	t.scan(key(kOldCount), nil, true, func(k, x []byte) bool {
		b := uint32(be8u(k[1:]))
		if s := (sum{int64(be8u(x)), int64(be8u(x[8:]))}); s != sums[b] {
			bad(errf(Internal, "bucket %d has %v older versions and bytes, and %v are recorded", b, sums[b], s))
		}
		delete(sums, b)
		return true
	})
	for b, s := range sums {
		bad(errf(Internal, "bucket %d has %v older versions and bytes, and none are recorded", b, s))
	}
}
