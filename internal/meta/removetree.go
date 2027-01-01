package meta

import "slices"

// A folder can be removed at once, however much is in it: it only loses its name.
// What is in it is removed later, some of it with each entry, as rm -rf would do:
// by unlink, so that open files, locks and a bucket's numbers are as with that.
// Until then whoever is in it already, as by a current directory, still sees it.

type (
	// RemoveTree is "remove-tree". It fails with NotDir for anything else.
	RemoveTree struct {
		Parent uint64 `msgpack:"p"`
		Name   string `msgpack:"n"`
		Ino    uint64 `msgpack:"i,omitempty"` // Changed for another than this, unless 0
	}
	// DropTrees is "trees-drop", which goes on with what is left of them.
	DropTrees struct{}
)

// dropItems is the most that one DropTrees removes. Others wait for it.
const dropItems = 500

func removeTree(t *tx, r *RemoveTree) (any, *Error) {
	p, err := t.dir(r.Parent)
	if err != nil {
		return nil, err
	}
	i, ok := t.lookup(p.Ino, r.Name)
	switch {
	case !ok:
		return nil, errf(NoEntry, "%s", r.Name)
	case r.Ino != 0 && i.Ino != r.Ino:
		return nil, errf(Changed, "%s", r.Name)
	case i.Kind != Dir:
		return nil, errf(NotDir, "%s", r.Name)
	}
	// Locked files would have to be looked for, and the rest kept around them.
	if b, ok := t.bucketByID(p.Bucket); ok && b.Lock != nil {
		return nil, errf(Invalid, "files in bucket %s can be locked, so a whole folder can't be removed at once. Use rm -rf on a mount, which leaves locked files", b.Name)
	}
	t.guard(i)
	if t.saw != nil { // who holds it knows more of it
		t.saw(i.Ino)
	}
	t.del(entryKey(p.Ino, r.Name, true))
	t.touch(p)
	t.loseTree(i)
	return nil, nil
}

// loseTree notes a folder that has just lost its name.
func (t *tx) loseTree(i *Inode) {
	t.count(i.Bucket, -1, -int64(i.Size))
	i.Parent, i.Name = 0, ""
	t.changed(i)
	t.put(key(kTree, be8(i.Ino)), nil)
}

// TreesLeft says whether anything is left of removed folders, and which unfilled
// ones are in the way of the next to go: many are filled by one entry, while a
// DropTrees that comes to one only asks for that.
func (v *View) TreesLeft() (some bool, fill []uint64) {
	v.t.scan(key(kTree), nil, false, func(k, _ []byte) bool {
		some = true
		if v.t.info.Unfilled == 0 {
			return false
		}
		ino := be8u(k[1:])
		if _, ok := v.t.like(ino); ok {
			fill = append(fill, ino)
		} else if l := v.t.liked(ino); l != 0 {
			fill = append(fill, l)
		} else {
			return false // it can go now
		}
		return len(fill) < fillItems/2
	})
	return some, fill
}

func dropTrees(t *tx, _ *DropTrees) (any, *Error) {
	var todo []uint64
	t.scan(key(kTree), nil, false, func(k, _ []byte) bool {
		todo = append(todo, be8u(k[1:]))
		return len(todo) < dropItems
	})
	items := dropItems
	for n := 0; n < len(todo) && items > 0; n++ {
		ino := todo[n]
		// What is to be copied from it comes first. That undoes this entry, so it
		// is only asked for at the beginning of one.
		if t.info.Unfilled > 0 {
			_, is := t.like(ino)
			liked := t.liked(ino)
			if (is || liked != 0) && n > 0 {
				return nil, nil
			} else if liked != 0 && !is {
				panic(unfilled{liked})
			}
			t.open(ino)
		}
		d, ok := t.inode(ino)
		if !ok {
			return nil, errf(Internal, "removed folder %d is missing", ino)
		}
		if t.saw != nil {
			t.saw(ino)
		}
		items--
		all := true
		t.scan(key(kEntry, be8(ino)), nil, true, func(k, v []byte) bool {
			if items <= 0 {
				all = false
				return false
			}
			items--
			i, ok := t.inode(be8u(v))
			if !ok {
				panic(storeError{errf(Internal, "folder %d names a missing file", ino)})
			}
			if i.Kind != Dir {
				t.unlink(d, string(k[9:]), i)
				return true
			}
			t.del(slices.Clone(k))
			t.loseTree(i)
			todo = append(todo, i.Ino)
			return true
		})
		if all {
			t.in(d.Bucket)
			t.del(key(kInode, be8(ino)))
			t.del(key(kTree, be8(ino)))
		}
		if _, ok := t.bucketByID(d.Bucket); !ok { // it was deleted since, and its numbers with it
			t.del(key(kCount, be8(uint64(d.Bucket))))
		}
	}
	return nil, nil
}
