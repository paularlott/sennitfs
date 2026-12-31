package meta

import (
	"strings"
)

// A folder can be made like another at once, however much is in that: it is only
// noted. What is in the other is put in it later, a folder at a time, and those
// in it are noted to be like theirs in turn. Until then it is unfilled.
//
// Nobody sees that, and it is as if all was copied when it was asked for:
//
//   - Whoever looks into an unfilled folder is refused with Unfilled, and so is
//     whoever changes something in a folder that an unfilled one is like, or in
//     one below that. Nothing is changed then.
//   - The active master, which these come to, fills what is in the way and does
//     it again. It fills all others too when there is time.
//
// So what unfilled folders are like never changes, and every chunk they will use
// is used by that as long.

// like is what an unfilled folder is to have, and how far that got.
type like struct {
	From uint64  `msgpack:"f"`
	UID  *uint32 `msgpack:"u,omitempty"` // of all in it, nil for as in From
	GID  *uint32 `msgpack:"g,omitempty"`
	// After is the last entry of From that was looked at. If that is a file with
	// many pieces, Ino is what is made of it, and gets them from Idx on.
	After string `msgpack:"a,omitempty"`
	Ino   uint64 `msgpack:"i,omitempty"`
	Idx   uint64 `msgpack:"x,omitempty"`
	// Keep is set in snapshots, which stay unfilled until something needs it.
	Keep bool `msgpack:"k,omitempty"`
}

type (
	// Clone makes an empty folder like another in the same bucket. It gets that
	// one's attributes, but for UID and GID if they are given, as does all in it.
	Clone struct {
		From uint64  `msgpack:"f"`
		Ino  uint64  `msgpack:"i"`
		UID  *uint32 `msgpack:"u,omitempty"`
		GID  *uint32 `msgpack:"g,omitempty"`
	} // Inode
	// Fill goes on with unfilled folders, in this order, and then with those made
	// in them, as far as one entry goes. Those that are filled already are left.
	Fill struct {
		Inos []uint64 `msgpack:"i"`
	}
)

// fillItems and MaxPieces are the most that one Fill makes. Others wait for it.
const fillItems = 200

// unfilled is passed up by panic, as it can be found wherever a folder is read.
type unfilled struct{ dir uint64 }

func (e unfilled) refusal() *Error {
	return &Error{Code: Unfilled, Text: "a folder is still being copied", Ino: e.dir}
}

func likeKey(ino uint64) []byte        { return key(kLike, be8(ino)) }
func likedKey(from, ino uint64) []byte { return key(kLiked, be8(from), be8(ino)) }

func (t *tx) like(ino uint64) (*like, bool) { return load[like](t, likeKey(ino)) }

// liked returns an unfilled folder that is like this one. What this entry changed
// isn't looked at.
func (t *tx) liked(from uint64) (ino uint64) {
	t.scan(key(kLiked, be8(from)), nil, false, func(k, _ []byte) bool { ino = be8u(k[9:]); return false })
	return ino
}

// open is to be called before what is in a folder is looked at.
func (t *tx) open(dir uint64) {
	if t.info.Unfilled == 0 {
		return
	}
	if _, ok := t.get(likeKey(dir)); ok {
		panic(unfilled{dir})
	}
}

// inTheWay returns a folder that this entry changed something in although what
// was there before is still to be copied, or 0.
func (t *tx) inTheWay() uint64 {
	was := &tx{b: t.b}
	seen := map[uint64]bool{}
	in := func(dir uint64) uint64 {
		for d := dir; d != 0 && !seen[d]; {
			seen[d] = true
			if _, ok := was.like(d); ok || was.liked(d) != 0 {
				return dir
			}
			i, ok := was.inode(d)
			if !ok || i.Snap == Snapshots {
				break // it is made by this entry
			}
			d = i.Parent
		}
		return 0
	}
	// What a file is belongs to all folders that it has a name in, and what a
	// folder is to the one it is in.
	file := func(ino uint64) uint64 {
		i, ok := was.inode(ino)
		if !ok {
			return 0
		}
		hit := in(i.Parent)
		if hit == 0 && i.Links > 0 {
			was.scan(key(kLink, be8(ino)), nil, false, func(k, _ []byte) bool { hit = in(be8u(k[9:])); return hit == 0 })
		}
		return hit
	}
	for _, k := range t.order {
		hit := uint64(0)
		switch k[0] {
		case kEntry:
			hit = in(be8u([]byte(k[1:9])))
		case kInode:
			ino := be8u([]byte(k[1:9]))
			if hit = file(ino); hit == 0 && t.dirty[k] == nil {
				hit = in(ino)
			}
		case kPiece:
			hit = file(be8u([]byte(k[1:9])))
		}
		if hit != 0 {
			return hit
		}
	}
	return 0
}

// Next returns the unfilled folder to go on with so that what is in dir can be
// seen and changed, or 0 if it can.
func (v *View) Next(dir uint64) uint64 {
	if v.t.info.Unfilled == 0 {
		return 0
	}
	if _, ok := v.t.like(dir); ok {
		return v.first(dir)
	}
	// The one highest up is copied first, which leads to those below.
	next := uint64(0)
	for d := dir; d != 0; {
		if l := v.t.liked(d); l != 0 {
			next = l
		}
		i, ok := v.t.inode(d)
		if !ok || i.Snap == Snapshots {
			break
		}
		d = i.Parent
	}
	return v.first(next)
}

// first is ino, or what has to be filled before that.
func (v *View) first(ino uint64) uint64 {
	for ino != 0 {
		l, ok := v.t.like(ino)
		if !ok {
			return 0
		}
		from := v.t.content(l.From)
		if _, ok := v.t.like(from); !ok {
			break
		}
		ino = from
	}
	return ino
}

// Unfilled returns unfilled folders to go on with: ino first, if it isn't 0, and
// then those from a number on, as many as one Fill may do. There are none only if
// none is left at all.
func (v *View) Unfilled(ino, from uint64) (l []uint64) {
	if ino != 0 {
		l = append(l, ino)
	}
	if v.t.info.Unfilled == v.t.info.Kept {
		return l
	}
	next := func(start []byte) {
		v.t.scan(key(kLike), start, true, func(k, b []byte) bool {
			if x := be8u(k[1:]); x != ino && !unpack[like](b).Keep {
				l = append(l, x)
			}
			return len(l) < fillItems/2
		})
	}
	if next(likeKey(from)); len(l) == 0 {
		next(nil)
	}
	if ino == 0 && len(l) > 0 { // what the first waits for may be anywhere
		if x := v.first(l[0]); x != l[0] {
			l = append([]uint64{x}, l...)
		}
	}
	return l
}

// Within lists those of some folders that are in another, or are it. Each folder
// on the way up is looked at once, however many of them are below it.
func (v *View) Within(in uint64, dirs []uint64) (l []uint64) {
	inside := map[uint64]bool{in: true}
	inside[0] = false // above the topmost
	for _, dir := range dirs {
		var way []uint64
		d, hit := dir, false
		for {
			known := false
			if hit, known = inside[d]; known {
				break
			}
			way = append(way, d)
			i, ok := v.t.inode(d)
			if !ok || i.Snap == Snapshots {
				break
			}
			d = i.Parent
		}
		for _, d := range way {
			inside[d] = hit
		}
		if hit {
			l = append(l, dir)
		}
	}
	return l
}

func (t *tx) within(i *Inode, dir uint64) bool {
	for i.Ino != dir {
		if i.Snap == Snapshots {
			return false
		}
		up, ok := t.inode(i.Parent)
		if !ok {
			return false
		}
		i = up
	}
	return true
}

func clone(t *tx, r *Clone) (any, *Error) {
	from, err := t.dir(r.From)
	if err != nil {
		return nil, err
	}
	to, err := t.dir(r.Ino)
	if err != nil {
		return nil, err
	}
	if from.Bucket != to.Bucket {
		return nil, errf(CrossBucket, "%d", r.From)
	}
	if t.within(from, to.Ino) || t.within(to, from.Ino) {
		return nil, errf(Invalid, "one of the folders is in the other")
	}
	if !t.emptyDir(to.Ino) {
		return nil, errf(NotEmpty, "%d", r.Ino)
	}
	// How much is in there isn't known yet, so it can go beyond the quota.
	b, _ := t.bucketByID(to.Bucket)
	if err := t.room(b, 1); err != nil {
		return nil, err
	}
	t.freeWithin(from.Ino)
	to.Mode, to.UID, to.GID, to.Mtime, to.Atime, to.Type, to.Meta, to.Implicit = from.Mode, from.UID, from.GID, from.Mtime, from.Atime, from.Type, from.Meta, false
	(&Attrs{UID: r.UID, GID: r.GID}).applyTo(to)
	t.changed(to)
	t.held = append(t.held, key(kHeld, be8(to.Ino))) // it isn't empty any more
	t.beLike(to.Ino, &like{From: from.Ino, UID: r.UID, GID: r.GID})
	return to, nil
}

// beLike notes that a folder is unfilled, if there is anything to put in it.
func (t *tx) beLike(ino uint64, l *like) bool {
	if _, ok := t.like(l.From); !ok && !t.filled[l.From] {
		some := false // this entry has changed nothing in there
		t.scan(key(kEntry, be8(l.From)), nil, false, func([]byte, []byte) bool { some = true; return false })
		if !some {
			return false
		}
	}
	if l.Keep {
		// Those of other snapshots that are the same as it are the same as this one.
		t.scan(key(kLiked, be8(l.From)), nil, false, func(k, _ []byte) bool {
			x := be8u(k[9:])
			if o, ok := t.like(x); ok && o.Keep && o.From == l.From {
				t.relike(x, o, ino)
			}
			return true
		})
		t.info.Kept++
	}
	t.save(likeKey(ino), l)
	t.put(likedKey(l.From, ino), nil)
	t.info.Unfilled++
	return true
}

// relike has an unfilled folder be like another that has the same in it.
func (t *tx) relike(ino uint64, l *like, from uint64) {
	t.del(likedKey(l.From, ino))
	l.From = from
	t.save(likeKey(ino), l)
	t.put(likedKey(from, ino), nil)
}

// unlike notes that a folder is unfilled no more.
func (t *tx) unlike(ino uint64, l *like) {
	t.del(likeKey(ino))
	t.del(likedKey(l.From, ino))
	t.info.Unfilled--
	if l.Keep {
		t.info.Kept--
	}
}

func fill(t *tx, r *Fill) (any, *Error) {
	t.filling = true
	todo := r.Inos
	t.filled = map[uint64]bool{}
	items, pieces := fillItems, uint64(MaxPieces)
	var u *uses
	var files, bytes int64
	bucket := uint32(0)
	for len(todo) > 0 && items > 0 && pieces > 0 {
		ino := todo[0]
		todo = todo[1:]
		l, ok := t.like(ino)
		if !ok {
			continue
		}
		src := t.content(l.From)
		if _, ok := t.like(src); ok || t.filled[src] {
			continue // that one first, and what this entry puts there can't be read yet
		}
		to, ok := t.inode(ino)
		if !ok {
			return nil, errf(Internal, "unfilled folder %d is missing", ino)
		}
		if u == nil {
			u = t.newUses(to.Bucket, nil, 0)
			u.shared, u.at, bucket = true, 0, to.Bucket
		}
		// more gives a new file pieces of the one it is like, and says whether
		// that was all.
		more := func(from *Inode) bool {
			cs := uint64(t.chunkSize(from))
			for n := (from.Size + cs - 1) / cs; l.Idx < n; l.Idx++ {
				if pieces == 0 {
					return false
				}
				pieces--
				if p, ok := t.piece(from.Ino, l.Idx); ok {
					u.addPiece(p)
					t.put(pieceKey(l.Ino, l.Idx), encodePiece(p))
				}
			}
			l.Ino, l.Idx = 0, 0
			return true
		}
		all := true
		if l.Ino != 0 {
			from, ok := t.lookup(src, l.After)
			if !ok {
				return nil, errf(Internal, "%q is missing from folder %d, which %d is like", l.After, l.From, ino)
			}
			all = more(from)
		}
		if all {
			prefix := key(kEntry, be8(src))
			start := prefix
			if l.After != "" {
				start = append(key(kEntry, be8(src), []byte(l.After)), 0)
			}
			t.scan(prefix, start, true, func(k, v []byte) bool {
				if items == 0 {
					all = false
					return false
				}
				items--
				from, ok := t.inode(be8u(v))
				if !ok {
					panic(storeError{errf(Internal, "folder %d names a missing file", l.From)})
				}
				l.After = string(k[len(prefix):])
				name := strings.TrimSuffix(l.After, "/")
				i := &Inode{Ino: t.newIno(), Bucket: to.Bucket, Kind: from.Kind, Mode: from.Mode, UID: from.UID, GID: from.GID, Size: from.Size, Mtime: from.Mtime, Atime: from.Atime,
					Data: t.index, Target: from.Target, Rdev: from.Rdev, ETag: from.ETag, Type: from.Type, Meta: from.Meta, Tags: from.Tags, ChunkSize: to.ChunkSize, Parent: ino, Name: name, Snap: to.Snap}
				(&Attrs{UID: l.UID, GID: l.GID}).applyTo(i)
				t.changed(i)
				t.put(entryKey(ino, name, i.Kind == Dir), be8(i.Ino))
				if i.Snap == 0 {
					files, bytes = files+1, bytes+int64(i.Size)
				}
				switch i.Kind {
				case Dir:
					if t.beLike(i.Ino, &like{From: from.Ino, UID: l.UID, GID: l.GID, Keep: l.Keep}) && !l.Keep {
						todo = append(todo, i.Ino)
					}
				case File:
					l.Ino = i.Ino
					all = more(from)
				}
				return all
			})
		}
		if !all {
			t.save(likeKey(ino), l)
			break
		}
		t.unlike(ino, l)
		t.filled[ino] = true
	}
	if u != nil {
		if files > 0 {
			t.count(bucket, files, bytes)
		}
		if err := u.finish(); err != nil {
			return nil, err
		}
	}
	return nil, nil
}
