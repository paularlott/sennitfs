package meta

import "slices"

// MaxGroups is how many groups a user can be in, as with NFS.
const MaxGroups = 16

// What Who.May is asked for, the bits of a mode.
const (
	MayRead  = 4
	MayWrite = 2
	MayExec  = 1 // of a folder: to get at what is in it
)

// Who is the user that a request is made for, by the ids that files know them
// by. In a bucket that goes by those (Bucket.Posix) the masters hold them to
// owner, group and mode as a mount does. With none, and in other buckets, nothing
// is checked, and what is made belongs to whoever the folder does.
type Who struct {
	UID  uint32   `msgpack:"u"`
	GIDs []uint32 `msgpack:"g"` // the first is that of new files
	// All is for one who may do everything: only new files are theirs.
	All bool `msgpack:"a,omitempty"`
}

// Who returns the user as files know them. One without a uid has none there.
func (u *User) Who() *Who { return &Who{UID: u.UID, GIDs: u.GIDs, All: u.Admin} }

// For returns who a request for something in a bucket is held to: nobody unless
// the bucket goes by owner and mode. Then a user has to have a uid, as they
// could get around the checks by not having one, or may do everything.
func (b *Bucket) For(w *Who) (*Who, *Error) {
	switch {
	case w == nil || !b.Posix:
		return nil, nil
	case w.UID != 0 && len(w.GIDs) > 0:
		return w, nil
	case w.All:
		return nil, nil
	}
	return nil, errf(Denied, "bucket %s goes by owner and mode, and the user has no uid", b.Name)
}

// ids checks the uid and groups of a user, 0 and 0 being none.
func (u *User) ids() *Error {
	var l []uint32
	for _, g := range u.GIDs {
		if !slices.Contains(l, g) {
			l = append(l, g)
		}
	}
	if u.GIDs = l; u.UID == 0 && len(l) == 1 && l[0] == 0 {
		u.GIDs = nil
	}
	const nobody = 1<<32 - 1 // chown takes it for "as it is"
	switch {
	case len(u.GIDs) > MaxGroups:
		return errf(Invalid, "a user can be in %d groups at most", MaxGroups)
	case u.UID == 0 && len(u.GIDs) > 0:
		return errf(Invalid, "a user with groups needs a uid other than 0")
	case u.UID != 0 && len(u.GIDs) == 0:
		return errf(Invalid, "a user with a uid needs a group")
	case u.UID == nobody || slices.Contains(u.GIDs, nobody):
		return errf(Invalid, "%d is no uid or gid", uint32(nobody))
	}
	return nil
}

func (w *Who) free() bool { return w == nil || w.All }

func (w *Who) in(gid uint32) bool { return slices.Contains(w.GIDs, gid) }

// May says whether the mode of a file or folder allows them something.
func (w *Who) May(i *Inode, what uint32) bool {
	if w.free() {
		return true
	}
	bits := i.Mode
	switch {
	case i.UID == w.UID:
		bits >>= 6
	case w.in(i.GID):
		bits >>= 3
	}
	return bits&what == what
}

// mayTake says whether they may take something out of a folder.
func (w *Who) mayTake(dir, i *Inode) bool {
	return w.May(dir, MayWrite|MayExec) && (w.free() || dir.Mode&01000 == 0 || dir.UID == w.UID || i.UID == w.UID)
}

// Owner is whom something new in a folder belongs to.
func (w *Who) Owner(dir *Inode) (uid, gid uint32) {
	if dir.Mode&02000 != 0 {
		return w.UID, dir.GID
	}
	return w.UID, w.GIDs[0]
}

// narrow leaves out of attributes what they can't set on a file: only root gives
// files away, and only the owner changes the mode.
func (w *Who) narrow(a Attrs, i *Inode) Attrs {
	if w.free() {
		return a
	}
	a.UID = nil
	if i.UID != w.UID {
		a.GID, a.Mode = nil, nil
		return a
	}
	gid := i.GID
	if a.GID != nil && !w.in(*a.GID) {
		a.GID = nil
	} else if a.GID != nil {
		gid = *a.GID
	}
	if a.Mode != nil && !w.in(gid) {
		m := *a.Mode &^ 02000
		a.Mode = &m
	}
	return a
}

// mayPut says whether they may put something at a path from a folder on, as
// putObject does.
func (t *tx) mayPut(w *Who, p *Inode, names []string, isDir bool) *Error {
	if w.free() {
		return nil
	}
	for k, n := range names {
		if !w.May(p, MayExec) {
			return errf(Denied, "%s", n)
		}
		i, ok := t.lookup(p.Ino, n)
		last := k == len(names)-1
		switch {
		case !ok && !w.May(p, MayWrite|MayExec),
			ok && last && (i.Kind == File || i.Kind == Dir && isDir) && !w.May(i, MayWrite),
			ok && last && i.Kind != File && i.Kind != Dir && !w.mayTake(p, i):
			return errf(Denied, "%s", n)
		case !ok || i.Kind != Dir:
			return nil
		}
		p = i
	}
	return nil
}
