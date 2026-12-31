package tree

import (
	"slices"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Who is a user who may do only what the files' modes allow, as with cp or
// rsync on a disk. For nil all is allowed.
type Who struct {
	UID, GID uint32
	Groups   []uint32 // others
}

func (w *Who) in(gid uint32) bool { return w.GID == gid || slices.Contains(w.Groups, gid) }

func (w *Who) owns(i *meta.Inode) bool { return w == nil || w.UID == i.UID }

// may says whether all of bits is allowed: 4 to read, 2 to write, 1 to go
// through a folder.
func (w *Who) may(i *meta.Inode, bits uint32) bool {
	if w == nil {
		return true
	}
	m := i.Mode
	switch {
	case w.UID == i.UID:
		m >>= 6
	case w.in(i.GID):
		m >>= 3
	}
	return m&bits == bits
}

// takes says whether something can be taken out of a folder, or replaced.
func (w *Who) takes(dir, i *meta.Inode) bool {
	return w.may(dir, 3) && (dir.Mode&01000 == 0 || w.owns(dir) || w.owns(i))
}

// own is what a copy of theirs has. The group is that asked for, the one of
// the source if they are in it, that of the folder if that says so, or theirs.
func (w *Who) own(src *meta.Inode, asked, folder *uint32) *meta.Attrs {
	gid, mode := w.GID, src.Mode
	if src.Kind == meta.Dir {
		mode &^= 06000
	} else {
		mode &^= 07000
	}
	switch {
	case asked != nil:
		gid = *asked
	case w.in(src.GID):
		gid = src.GID
		if src.Kind == meta.Dir {
			mode |= src.Mode & 02000
		}
	case folder != nil:
		gid = *folder
	}
	if folder != nil && gid == *folder && src.Kind == meta.Dir {
		mode |= 02000
	}
	return &meta.Attrs{UID: &w.UID, GID: &gid, Mode: &mode}
}

// Asks says whether an owner can be asked for with --chown.
func (w *Who) Asks(uid, gid *uint32) bool {
	return w == nil || (uid == nil || *uid == w.UID) && (gid == nil || w.in(*gid))
}
