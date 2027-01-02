package meta

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"time"
)

// View is the state at one moment, for reading.
type View struct{ t *tx }

// View calls fn with the state as it is now. fn must not call State's methods.
func (s *State) View(fn func(*View) error) (err error) {
	s.use.RLock()
	defer s.use.RUnlock()
	defer func() {
		if p := recover(); p != nil {
			switch p := p.(type) {
			case storeError:
				err = p.err
			case interface{ refusal() *Error }:
				err = p.refusal()
			default:
				panic(p)
			}
		}
	}()
	addrs := s.addrs.Load() // before the snapshot
	b := s.db.NewSnapshot()
	defer b.Close()
	t := &tx{b: b, addrs: addrs}
	if i, ok := load[Info](t, key(kInfo)); ok {
		t.info = *i
	}
	if x, ok := load[Timing](t, key(kInfo, []byte("timing"))); ok {
		t.time = *x
	}
	t.now = max(t.info.Now, time.Now().UnixNano())
	return fn(&View{t})
}

func fail(e *Error) error {
	if e == nil {
		return nil
	}
	return e
}

func (v *View) Info() Info     { return v.t.info }
func (v *View) Timing() Timing { return v.t.time }

func (v *View) Inode(ino uint64) (*Inode, error) {
	i, ok := v.t.inode(ino)
	if !ok || i.Unlinked > Removed && i.Unlinked != Kept {
		return nil, errf(Stale, "%d", ino)
	}
	v.t.shows(ino)
	return i, nil
}

func (v *View) Lookup(parent uint64, name string) (*Inode, error) {
	p, err := v.t.dir(parent)
	if err != nil {
		return nil, err
	}
	if name == ".." {
		if p.Parent == 0 {
			return p, nil
		}
		return v.Inode(p.Parent)
	}
	i, ok := v.t.lookup(parent, name)
	if !ok {
		return nil, errf(NoEntry, "%s", name)
	}
	v.t.shows(i.Ino)
	return i.as(parent, name), nil
}

// Path finds what an S3 key names. A key ending in "/" names only a folder,
// one without never does.
func (v *View) Path(bucket, path string) (*Inode, error) {
	return v.path(&QPath{Bucket: bucket, Path: path})
}

func (v *View) path(q *QPath) (*Inode, error) {
	bucket, path := q.Bucket, q.Path
	b, ok := v.t.bucket(bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", bucket)
	}
	by, e := b.For(q.By)
	if e != nil {
		return nil, e
	}
	names, isDir, e := SplitPath(path)
	if e != nil {
		return nil, errf(NoEntry, "%s", path)
	}
	i, _ := v.t.inode(b.Root)
	parent := uint64(0)
	for _, n := range names {
		if i == nil || i.Kind != Dir {
			return nil, errf(NoEntry, "%s", path)
		}
		if !by.May(i, MayExec) {
			return nil, errf(Denied, "%s", path)
		}
		parent = i.Ino
		if i, ok = v.t.lookup(i.Ino, n); !ok {
			e := errf(NoEntry, "%s", path)
			if b.Versioning != Unversioned && !isDir {
				if at, x := v.t.newest(b.ID, path); x != nil && x.Ino == 0 {
					e.Marker = x.id(at)
				}
			}
			return nil, e
		}
	}
	if isDir != (i.Kind == Dir) || i.Kind != Dir && i.Kind != File || isDir && i.Implicit {
		return nil, errf(NoEntry, "%s", path)
	}
	if !by.May(i, q.Need) {
		return nil, errf(Denied, "%s", path)
	}
	v.t.shows(i.Ino)
	return i.as(parent, names[len(names)-1]), nil
}

// ReadDir lists a folder from after a name on. after is a name as Entry.Key
// gives it.
func (v *View) ReadDir(ino uint64, after string, max int) (list []*Inode, more bool, err error) {
	if _, e := v.t.dir(ino); e != nil {
		return nil, false, e
	}
	in := inodes{t: v.t}
	defer in.close()
	v.entries(ino, after, func(name string, child uint64) bool {
		if len(list) == max {
			more = true
			return false
		}
		if i, ok := in.get(child); ok {
			v.t.shows(child)
			list = append(list, i.as(ino, strings.TrimSuffix(name, "/")))
		}
		return true
	})
	return list, more, nil
}

// EntryKey is a name as folders are ordered by: a folder's ends in "/".
func (i *Inode) EntryKey() string {
	if i.Kind == Dir {
		return i.Name + "/"
	}
	return i.Name
}

// entries walks a folder's entries whose key is after a given one.
func (v *View) entries(ino uint64, after string, fn func(key string, child uint64) bool) {
	v.t.open(ino)
	prefix := key(kEntry, be8(ino))
	start := prefix
	if after != "" {
		start = append(bytes.Clone(prefix), after...)
		start = append(start, 0)
	}
	v.t.scan(prefix, start, true, func(k, val []byte) bool {
		return fn(string(k[len(prefix):]), be8u(val))
	})
}

// Object is a file as S3 lists it.
type Object struct {
	Path  string `msgpack:"p"`
	Size  uint64 `msgpack:"s"`
	Mtime int64  `msgpack:"t"`
	Tag   string `msgpack:"e"`
	Ver   uint64 `msgpack:"v,omitempty"` // its version's id
	inode *Inode
}

type Listing struct {
	Objects  []Object `msgpack:"o"`
	Prefixes []string `msgpack:"p"`
	Next     string   `msgpack:"n"` // to continue after, "" at the end
}

// List lists files by path, in order, from after a path on. With delimiter "/"
// it lists one level, and folders as prefixes. No other delimiter works.
func (v *View) List(bucket, prefix, delimiter, after string, max int) (*Listing, error) {
	return v.list(bucket, prefix, delimiter, after, max, nil)
}

func (v *View) list(bucket, prefix, delimiter, after string, max int, by *Who) (*Listing, error) {
	b, ok := v.t.bucket(bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", bucket)
	}
	if delimiter != "" && delimiter != "/" {
		return nil, errf(Invalid, "delimiter %q", delimiter)
	}
	by, e := b.For(by)
	if e != nil {
		return nil, e
	}
	l := &Listing{}
	if max <= 0 {
		return l, nil
	}
	// Start in the folder the prefix leads to.
	dir, base := b.Root, ""
	at, ok := v.t.inode(dir)
	if !ok {
		return nil, errf(Internal, "bucket %s has no root", bucket)
	}
	if n := strings.LastIndexByte(prefix, '/'); n >= 0 {
		base = prefix[:n+1]
		for _, name := range strings.Split(prefix[:n], "/") {
			if !by.May(at, MayExec) {
				return nil, errf(Denied, "%s", prefix)
			}
			i, ok := v.t.lookup(dir, name)
			if !ok || i.Kind != Dir {
				return l, nil
			}
			dir, at = i.Ino, i
		}
		// The folder itself is an object, when it was made as one.
		if i, _ := v.t.inode(dir); i != nil && !i.Implicit && base == prefix && after < base && base != "" {
			l.Objects = append(l.Objects, Object{Path: base, Mtime: i.Mtime, Tag: i.Tag()})
		}
	}
	if !by.May(at, MayRead|MayExec) {
		return nil, errf(Denied, "%s", prefix)
	}
	last := ""
	if len(l.Objects) > 0 {
		last = base
	}
	in := inodes{t: v.t}
	defer in.close()
	var walk func(dir uint64, base string) bool // false: full
	walk = func(dir uint64, base string) bool {
		from := ""
		if after > base {
			if rest, in := strings.CutPrefix(after, base); in {
				from = rest
				if n := strings.IndexByte(rest, '/'); n >= 0 {
					from = rest[:n+1]
				}
			} else {
				return true // all of it comes before
			}
		}
		// Entries are read a page at a time: iterators can't be nested deeply.
		type entry struct {
			key string
			ino uint64
		}
		v.t.open(dir)
		inclusive := from != "" // the entry after lies in is looked into again
		for {
			var page []entry
			prefixKey := key(kEntry, be8(dir))
			start := append(bytes.Clone(prefixKey), from...)
			if from != "" && !inclusive {
				start = append(start, 0)
			}
			inclusive = false
			v.t.scan(prefixKey, start, true, func(k, val []byte) bool {
				page = append(page, entry{string(k[len(prefixKey):]), be8u(val)})
				return len(page) < 256
			})
			for _, e := range page {
				from = e.key
				path := base + e.key
				isDir := strings.HasSuffix(e.key, "/")
				if !strings.HasPrefix(path, prefix) && !(isDir && strings.HasPrefix(prefix, path)) {
					if path > prefix {
						return true
					}
					continue
				}
				if !isDir && path <= after || isDir && path <= after && (delimiter != "" || !strings.HasPrefix(after, path)) {
					continue
				}
				if isDir && delimiter != "" {
					if len(l.Objects)+len(l.Prefixes) == max {
						l.Next = last
						return false
					}
					l.Prefixes = append(l.Prefixes, path)
					last = path
					continue
				}
				i, ok := in.get(e.ino)
				if !ok || i.Kind != Dir && i.Kind != File {
					continue
				}
				v.t.shows(e.ino)
				if path > after && !(isDir && i.Implicit) {
					if len(l.Objects)+len(l.Prefixes) == max {
						l.Next = last
						return false
					}
					l.Objects = append(l.Objects, Object{Path: path, Size: i.Size, Mtime: i.Mtime, Tag: i.Tag(), Ver: i.Ver, inode: i})
					last = path
				}
				if isDir && by.May(i, MayRead|MayExec) && !walk(e.ino, path) {
					return false
				}
			}
			if len(page) < 256 {
				return true
			}
		}
	}
	walk(dir, base)
	return l, nil
}

// Place is where a chunk can be read.
type Place struct {
	Piece  Piece    `msgpack:"p"`
	Copies []Copy   `msgpack:"c"`
	Layers [][]Copy `msgpack:"l,omitempty"` // of each of the piece's
}

// Pieces returns the pieces of a file from index first on, with where they are,
// and the file as it was at that moment.
func (v *View) Pieces(ino, first uint64, count int) (*Inode, []Place, error) {
	i, err := v.t.readable(ino)
	if err != nil {
		return nil, nil, err
	}
	v.t.shows(ino)
	var out []Place
	prefix := key(kPiece, be8(ino))
	v.t.scan(prefix, pieceKey(ino, first), true, func(k, val []byte) bool {
		p := decodePiece(be8u(k[9:]), val)
		if p.Idx >= first+uint64(count) {
			return false
		}
		out = append(out, Place{Piece: p})
		return true
	})
	// Small changes made together are in one chunk, whatever pieces they are of.
	layers := map[Hash][]Copy{}
	for n := range out {
		p := &out[n]
		if p.Piece.Size > 0 {
			p.Copies = v.copies(ino, p.Piece.Hash)
		}
		for _, l := range p.Piece.Layers {
			c, ok := layers[l.Hash]
			if !ok {
				c = v.copies(ino, l.Hash)
				layers[l.Hash] = c
			}
			p.Layers = append(p.Layers, c)
		}
	}
	return i, out, nil
}

// copies returns where a chunk of a file can be read.
func (v *View) copies(ino uint64, h Hash) []Copy {
	c, ok := v.t.chunk(h)
	if !ok {
		return nil
	}
	return c.Copies
}

func (v *View) Chunk(h Hash) (*Chunk, bool) { return v.t.chunk(h) }
func (v *View) Need(c *Chunk) int {
	return v.t.need(c, func(b *Bucket, u Use) int { return Total(b.Rule(v.t.aged(b, u))) })
}

// Going says whether a chunk is only in files of deleted buckets, which are still
// to be purged.
func (v *View) Going(c *Chunk) bool {
	return c.Used() && !slices.ContainsFunc(c.Uses, func(u Use) bool { _, ok := v.t.asking(u.Bucket); return ok })
}

// Archived says whether a chunk is where a bucket keeps what was written long ago.
func (v *View) Archived(c *Chunk) bool {
	return slices.ContainsFunc(c.Uses, func(u Use) bool {
		b, ok := v.t.asking(u.Bucket)
		return ok && v.t.aged(b, u)
	})
}

// NeedNow is Need for the copies that a write waits for.
func (v *View) NeedNow(c *Chunk) int {
	return v.t.need(c, func(b *Bucket, _ Use) int { return b.Writes() })
}

// Chunks walks the records of chunks after a hash.
func (v *View) Chunks(after *Hash, max int) (list []*Chunk) {
	start := key(kChunk)
	if after != nil {
		start = append(chunkKey(*after), 0)
	}
	v.t.scan(key(kChunk), start, true, func(k, val []byte) bool {
		c := unpackChunk(val)
		copy(c.Hash[:], k[1:])
		list = append(list, c)
		return len(list) < max
	})
	return list
}

func (v *View) IsCondemned(c Copy) bool { return v.t.condemned(c) }

// CondemnedOn lists the condemned copies on a chunk server, after a stamp.
func (v *View) CondemnedOn(server string, after *Stamp, max int) (list []Condemned) {
	prefix := key(kCondemned, []byte(server), []byte{0})
	start := prefix
	if after != nil {
		start = append(condemnedKey(server, *after), 0)
	}
	v.t.scan(prefix, start, true, func(k, val []byte) bool {
		var c Condemned
		if err := Decode(val, &c); err != nil {
			panic(storeError{err})
		}
		c.Server = server
		copy(c.Stamp[:], k[len(prefix):])
		list = append(list, c)
		return len(list) < max
	})
	return list
}

// Leaving is how many bytes are condemned on each disk of a chunk server.
func (v *View) Leaving(server string) map[string]uint64 {
	out, prefix := map[string]uint64{}, leavingKey(server, "")
	v.t.scan(prefix, nil, true, func(k, val []byte) bool {
		out[string(k[len(prefix):])] = be8u(val)
		return true
	})
	return out
}

func all[T any](v *View, letter byte) (list []*T) {
	v.t.scan(key(letter), nil, true, func(_, val []byte) bool {
		x := new(T)
		if err := Decode(val, x); err != nil {
			panic(storeError{err})
		}
		list = append(list, x)
		return true
	})
	return list
}

func (v *View) Buckets() []*Bucket {
	l := all[Bucket](v, kBucket)
	for _, b := range l {
		v.fill(b)
	}
	return l
}

func (v *View) fill(b *Bucket) {
	if c, ok := v.t.get(key(kCount, be8(uint64(b.ID)))); ok {
		b.Files, b.Bytes = int64(be8u(c)), int64(be8u(c[8:]))
	}
	if b.Versioning != Unversioned {
		b.OldVersions, b.OldBytes = v.t.oldCount(b.ID)
	}
}

func (v *View) Bucket(name string) (*Bucket, error) {
	b, ok := v.t.bucket(name)
	if !ok {
		return nil, errf(NoBucket, "%s", name)
	}
	v.fill(b)
	return b, nil
}

func (v *View) BucketByID(id uint32) (*Bucket, bool) { return v.t.bucketByID(id) }
func (v *View) Servers() (list []*Server) {
	v.t.scan(key(kServer), nil, true, func(_, val []byte) bool {
		list = append(list, serverOf(val).clone())
		return true
	})
	return list
}

func (v *View) Users() []*User       { return all[User](v, kUser) }
func (v *View) Sessions() []*Session { return all[Session](v, kSession) }

func (v *View) User(accessKey string) (*User, bool) {
	return load[User](v.t, key(kUser, []byte(accessKey)))
}

func (v *View) Session(id uint64) (*Session, bool) {
	return load[Session](v.t, key(kSession, be8(id)))
}

// Locked counts the files that have locks, up to max, and those whose locks a
// session keeps, as it isn't known whether they have any.
func (v *View) Locked(max int) (n int) {
	v.t.scan(key(kLock), nil, false, func(_, _ []byte) bool { n++; return n < max })
	return n
}

// KeptBy returns the session that keeps the locks of a file, 0 for none.
func (v *View) KeptBy(ino uint64) uint64 { by, _ := v.t.keptBy(ino); return by }

// TestLock returns the lock in the way of l, nil for none.
func (v *View) TestLock(ino uint64, l *Lock) *Lock { return Conflict(v.t.locks(ino), l) }

func (v *View) Upload(id string, withParts bool) (*Upload, []Part, error) {
	u, ok := load[Upload](v.t, key(kUpload, []byte(id)))
	if !ok {
		return nil, nil, errf(NoEntry, "upload %s", id)
	}
	if !withParts {
		return u, nil, nil
	}
	var parts []Part
	v.t.scan(partKey(id, 0)[:len(id)+2], nil, true, func(_, val []byte) bool {
		var p Part
		if err := Decode(val, &p); err != nil {
			panic(storeError{err})
		}
		parts = append(parts, p)
		return true
	})
	return u, parts, nil
}

func (v *View) Uploads(bucket uint32) (list []*Upload) {
	for _, u := range all[Upload](v, kUpload) {
		if u.Bucket == bucket {
			list = append(list, u)
		}
	}
	return list
}

// ToPurge lists removed files whose time is up.
func (v *View) ToPurge(now int64, max int) (list []uint64) {
	list, _ = v.Purging(now, max)
	return list
}

// Purging is ToPurge, and says until when there can't be any others, however
// many are removed meanwhile. It looks at every file that is still kept.
func (v *View) Purging(now int64, max int) (list []uint64, until int64) {
	time := v.t.time
	least := min(time.Removed, time.Build)
	until = now + least
	v.t.scan(key(kRemoved), nil, true, func(k, val []byte) bool {
		at, ino := int64(be8u(val)), be8u(k[1:])
		if now-at < least {
			until = min(until, at+least)
			return true
		}
		keep := time.Removed
		if i, ok := v.t.inode(ino); ok && i.Unlinked == Building {
			keep = time.Build
		} else if !ok {
			keep = 0
		}
		// Those being built still are passed over, however many there are.
		if now-at < keep {
			until = min(until, at+keep)
			return true
		}
		list = append(list, ino)
		return len(list) < max
	})
	return list, until
}

// Check looks through the whole state for contradictions. It is for tests and
// for an operator, and reads everything.
func (v *View) Check() (problems []string) {
	bad := func(e *Error) { problems = append(problems, e.Error()) }
	condemned := map[string]uint64{}
	v.t.scan(key(kCondemned), nil, true, func(k, val []byte) bool {
		var c Condemned
		if err := Decode(val, &c); err != nil {
			panic(storeError{err})
		}
		if c.Size > 0 {
			condemned[string(leavingKey(string(k[1:len(k)-len(c.Stamp)-1]), c.Disk))] += uint64(c.Size)
		}
		return true
	})
	v.t.scan(key(kLeaving), nil, true, func(k, val []byte) bool {
		if n := condemned[string(k)]; n != be8u(val) {
			bad(errf(Internal, "%d bytes are condemned on %q, and %d are recorded", n, k[1:], be8u(val)))
		}
		delete(condemned, string(k))
		return true
	})
	for k, n := range condemned {
		bad(errf(Internal, "%d bytes are condemned on %q, and none are recorded", n, k[1:]))
	}
	type ref struct {
		h Hash
		b uint32
	}
	uses := map[ref]uint64{}
	bucketOf := map[uint64]uint32{}
	size := map[uint64]uint64{}
	cut := map[uint64]uint64{}
	names, links := map[uint64]int{}, map[uint64]uint32{} // of files with several
	for _, i := range all[Inode](v, kInode) {
		bucketOf[i.Ino], size[i.Ino], cut[i.Ino] = i.Bucket, i.Size, uint64(v.t.chunkSize(i))
		if i.Unlinked == 0 && i.Parent != 0 && i.Snap != Snapshots {
			if names[i.Ino] = int(i.Links) + 1; i.Kind == Dir && i.Links != 0 {
				bad(errf(Internal, "folder %d has %d names", i.Ino, i.Links+1))
			}
			if c, ok := v.t.get(entryKey(i.Parent, i.Name, i.Kind == Dir)); !ok || be8u(c) != i.Ino {
				bad(errf(Internal, "file %d isn't in its folder %d as %q", i.Ino, i.Parent, i.Name))
			}
		}
	}
	v.t.scan(key(kEntry), nil, true, func(k, val []byte) bool {
		if _, ok := bucketOf[be8u(val)]; !ok {
			bad(errf(Internal, "entry %q names missing file %d", k[9:], be8u(val)))
		}
		names[be8u(val)]--
		return true
	})
	v.t.scan(key(kLink), nil, true, func(k, _ []byte) bool {
		ino := be8u(k[1:])
		links[ino]++
		if c, ok := v.t.get(entryKey(be8u(k[9:]), string(k[17:]), false)); !ok || be8u(c) != ino {
			bad(errf(Internal, "file %d isn't in folder %d as %q", ino, be8u(k[9:]), k[17:]))
		}
		return true
	})
	for ino, n := range names {
		if n != 0 {
			bad(errf(Internal, "file %d has %d names less than it says", ino, n))
		}
	}
	for _, i := range all[Inode](v, kInode) {
		if links[i.Ino] != i.Links {
			bad(errf(Internal, "file %d has %d more names, and %d are recorded", i.Ino, i.Links, links[i.Ino]))
		}
		delete(links, i.Ino)
	}
	for ino, n := range links {
		bad(errf(Internal, "%d names of missing file %d", n, ino))
	}
	v.t.scan(key(kPiece), nil, true, func(k, val []byte) bool {
		ino, p := be8u(k[1:]), decodePiece(be8u(k[9:]), val)
		b, ok := bucketOf[ino]
		if !ok {
			bad(errf(Internal, "piece %d of missing file %d", p.Idx, ino))
			return true
		}
		if p.Idx*cut[ino]+uint64(p.End()) > size[ino] {
			bad(errf(Internal, "piece %d of file %d is beyond its end", p.Idx, ino))
		}
		if p.Size > 0 {
			uses[ref{p.Hash, b}]++
		}
		for _, l := range p.Layers {
			uses[ref{l.Hash, b}]++
		}
		return true
	})
	v.t.scan(key(kChunk), nil, true, func(k, val []byte) bool {
		var c Chunk
		if err := Decode(val, &c); err != nil {
			panic(storeError{err})
		}
		copy(c.Hash[:], k[1:])
		for _, u := range c.Uses {
			r := ref{c.Hash, u.Bucket}
			if uses[r] != u.N {
				bad(errf(Internal, "chunk %s: %d uses recorded in bucket %d, %d found", c.Hash, u.N, u.Bucket, uses[r]))
			}
			delete(uses, r)
		}
		if c.Used() != (c.Unused == 0) {
			bad(errf(Internal, "chunk %s: unused since %d with %d uses", c.Hash, c.Unused, len(c.Uses)))
		}
		return true
	})
	for r, n := range uses {
		bad(errf(Internal, "chunk %s has %d uses in bucket %d and no record", r.h, n, r.b))
	}
	n := uint64(0)
	v.t.scan(key(kLike), nil, true, func(k, val []byte) bool {
		n++
		var l like
		if err := Decode(val, &l); err != nil {
			panic(storeError{err})
		}
		ino := be8u(k[1:])
		if _, ok := bucketOf[ino]; !ok {
			bad(errf(Internal, "missing folder %d is to be filled", ino))
		}
		if _, ok := bucketOf[l.From]; !ok {
			bad(errf(Internal, "folder %d is like %d, which is missing", ino, l.From))
		}
		if _, ok := v.t.get(likedKey(l.From, ino)); !ok {
			bad(errf(Internal, "folder %d is like %d, which isn't noted there", ino, l.From))
		}
		return true
	})
	if v.t.scan(key(kLiked), nil, false, func([]byte, []byte) bool { n--; return true }); n != 0 {
		bad(errf(Internal, "folders to be filled are noted %d times more than what they are like", int64(n)))
	}
	if v.t.scan(key(kLike), nil, false, func([]byte, []byte) bool { n++; return true }); n != v.t.info.Unfilled {
		bad(errf(Internal, "%d folders are to be filled, and %d are recorded", n, v.t.info.Unfilled))
	}
	v.checkSnapshots(bad)
	v.checkVersions(bad)
	v.checkLifecycle(bad)
	v.checkPolicies(bad)
	n = 0
	for _, j := range all[Journal](v, kJournal) {
		n++
		if i, ok := v.t.inode(j.Ino); !ok || i.Kind != File || i.Unlinked != 0 {
			bad(errf(Internal, "file %d has a journal and isn't there", j.Ino))
		}
		if _, ok := v.Session(j.Session); !ok && !j.Sealed {
			bad(errf(Internal, "the journal of file %d is of a session that ended, and not sealed", j.Ino))
		}
	}
	if n != v.t.info.Journals {
		bad(errf(Internal, "%d files have a journal, and %d are recorded", n, v.t.info.Journals))
	}
	slices.Sort(problems)
	return problems
}

// CodeOf returns the code of an error, Internal for one that has none.
func CodeOf(err error) Code {
	if err == nil {
		return OK
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return Internal
}
