package meta

// A file can have several names, in one folder or in many: hard links. Its inode
// has one of them, as every inode has. The others are records of their own, under
// the inode's number, so a file with very many names costs no more to change. When
// the one in the inode goes, the first of the others takes its place.
//
// So Parent and Name are exact for all that have one name, and for one that has
// several they are true but not all of it. What is found by a name is given out as
// having that one: see as. Two things go by an inode's Parent alone, and may:
//
//   - A folder that a gateway holds is called back when somebody asks for a file in
//     it by number. What a holder keeps from others are files it made, folders, and
//     that a file is replaced. The first have one name, and a file that has several
//     is never replaced in a gateway's memory (Client.RenameDraft). To give a file
//     its second name is to ask for it, so its folder is called back then.
//   - What a gateway remembers of a file is forgotten by the file's number,
//     whatever folder it was found in.

func linkKey(ino, parent uint64, name string) []byte {
	return key(kLink, be8(ino), be8(parent), []byte(name))
}

// as is the inode as it is found under one of its names.
func (i *Inode) as(parent uint64, name string) *Inode {
	if i.Parent == parent && i.Name == name || i.Links == 0 {
		return i
	}
	x := *i
	x.Parent, x.Name = parent, name
	return &x
}

// As is the inode as it is found under a name in a folder. It isn't changed.
func (i *Inode) As(parent uint64, name string) *Inode { return i.as(parent, name) }

// Nlink is the number of names it has, 0 for one that was removed. Of a folder
// it is 1, which says that those in it aren't counted.
func (i *Inode) Nlink() uint32 {
	if i.Unlinked != 0 {
		return 0
	}
	return i.Links + 1
}

// AccessTime is the time of its last access, as far as that is kept.
func (i *Inode) AccessTime() int64 {
	if i.Atime == 0 {
		return i.Mtime
	}
	return i.Atime
}

func linkFile(t *tx, r *Link) (any, *Error) {
	i, ok := t.inode(r.Ino)
	switch {
	case !ok || i.Unlinked == Building || i.Unlinked > Removed:
		return nil, errf(Stale, "%d", r.Ino)
	case i.Unlinked != 0:
		return nil, errf(NoEntry, "%d was removed", r.Ino)
	case i.Kind == Dir:
		return nil, errf(IsDir, "%d", r.Ino)
	case !ValidName(r.Name):
		return nil, errf(Invalid, "name %q", r.Name)
	}
	if err := t.retained(i); err != nil {
		return nil, err // with a second name it would be no version of an object
	}
	p, err := t.dir(r.Parent)
	if err != nil {
		return nil, err
	}
	if p.Bucket != i.Bucket {
		return nil, errf(CrossBucket, "%s", r.Name)
	}
	if _, ok := t.lookup(p.Ino, r.Name); ok {
		return nil, errf(Exists, "%s", r.Name)
	}
	if i.Nlink() >= MaxLinks {
		return nil, errf(TooMany, "%d has %d names", r.Ino, i.Nlink())
	}
	t.put(entryKey(p.Ino, r.Name, false), be8(i.Ino))
	t.put(linkKey(i.Ino, p.Ino, r.Name), nil)
	i.Links++
	t.changed(i)
	p.Implicit = false
	t.touch(p)
	return i.as(p.Ino, r.Name), nil
}

// dropLink takes one of several names from an inode. The caller saves that.
func (t *tx) dropLink(i *Inode, parent uint64, name string) {
	if i.Parent == parent && i.Name == name {
		i.Parent, i.Name = t.otherName(i.Ino)
		parent, name = i.Parent, i.Name
	}
	t.del(linkKey(i.Ino, parent, name))
	i.Links--
}

// moveLink gives an inode another name for one it has. The caller saves that.
func (t *tx) moveLink(i *Inode, parent uint64, name string, toParent uint64, toName string) {
	if i.Parent == parent && i.Name == name {
		i.Parent, i.Name = toParent, toName
		return
	}
	t.del(linkKey(i.Ino, parent, name))
	t.put(linkKey(i.Ino, toParent, toName), nil)
}

// otherName is the first of the names that aren't in the inode, as they are with
// what this entry has changed.
func (t *tx) otherName(ino uint64) (parent uint64, name string) {
	prefix, first := key(kLink, be8(ino)), ""
	t.scan(prefix, nil, false, func(k, _ []byte) bool {
		if v, ok := t.dirty[string(k)]; ok && v == nil {
			return true // removed by this entry
		}
		first = string(k)
		return false
	})
	for k, v := range t.dirty { // any order: the least is wanted
		if v != nil && len(k) > len(prefix) && k[:len(prefix)] == string(prefix) && (first == "" || k < first) {
			first = k
		}
	}
	if first == "" {
		panic(storeError{errf(Internal, "file %d has no other name", ino)})
	}
	return be8u([]byte(first)[9:]), first[17:]
}
