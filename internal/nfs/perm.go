package nfs

import (
	"context"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennit/internal/meta"
)

// Who may do what is checked here, by the rules of Linux's own server. Its
// client asks ACCESS before some things, but leaves chmod, chown, changes to
// folders and opening a file to write to the server.
//
// A check and the change it allows are two steps, and another server can make a
// change in between. Where that could give away a file (chmod, chown) the change
// is only made if the file is still the one that was checked.

var (
	errAccess = fail(gonfs.NFSStatusAccess, nil)
	errPerm   = fail(gonfs.NFSStatusPerm, nil)
)

// caller says whom a caller is taken for. One that doesn't say, and root if it
// isn't believed, is the default user.
func (o *Options) caller(c *gonfs.Cred) *gonfs.Cred {
	if !c.Known {
		return &gonfs.Cred{Known: true, UID: o.DefaultUID, GID: o.DefaultGID}
	}
	if !o.RootSquash {
		return c
	}
	n := &gonfs.Cred{Known: true, Machine: c.Machine, UID: c.UID, GID: c.GID}
	if n.UID == 0 {
		n.UID = o.DefaultUID
	}
	if n.GID == 0 {
		n.GID = o.DefaultGID
	}
	for _, g := range c.GIDs {
		if g == 0 {
			g = o.DefaultGID
		}
		n.GIDs = append(n.GIDs, g)
	}
	return n
}

// folder checks that the caller may do something in a folder. It returns the
// folder, but nil to root, who may do anything.
func (b *backend) folder(ctx context.Context, c *gonfs.Cred, dir uint64, what uint32) (*gonfs.Attr, error) {
	if c.Root() {
		return nil, nil
	}
	d, err := b.GetAttr(ctx, dir)
	switch {
	case err != nil:
		return nil, err
	case d.Type != gonfs.FileTypeDirectory:
		return nil, fail(gonfs.NFSStatusNotDir, nil)
	case !d.May(c, what):
		return nil, errAccess
	}
	return d, nil
}

// mayAdd checks that the caller may add a name to a folder. If not, but the
// name is there, it says so: that is what `mkdir -p` wants to hear.
func (b *backend) mayAdd(ctx context.Context, c *gonfs.Cred, dir uint64, name string) (*gonfs.Attr, error) {
	d, err := b.folder(ctx, c, dir, gonfs.MayWrite|gonfs.MayExec)
	if err != nil && codeOf(err) == gonfs.NFSStatusAccess {
		if _, e := b.Lookup(ctx, c, dir, name); e == nil {
			return nil, fail(gonfs.NFSStatusExist, nil)
		}
	}
	return d, err
}

// mayTake checks that the caller may take a name out of a folder. In a sticky
// one only the owner of the entry or of the folder may.
func (b *backend) mayTake(ctx context.Context, c *gonfs.Cred, dir uint64, name string) error {
	d, err := b.folder(ctx, c, dir, gonfs.MayWrite|gonfs.MayExec)
	if err != nil || d == nil || d.Mode&01000 == 0 || c.Owns(d) {
		return err
	}
	a, err := b.lookup(ctx, dir, name)
	if err == nil && !c.Owns(a) {
		err = errPerm
	}
	return err
}

func (b *backend) mayRename(ctx context.Context, c *gonfs.Cred, fromDir uint64, from string, toDir uint64, to string) error {
	if c.Root() {
		return nil
	}
	if err := b.mayTake(ctx, c, fromDir, from); err != nil {
		return err
	}
	if err := b.mayTake(ctx, c, toDir, to); err != nil && codeOf(err) != gonfs.NFSStatusNoEnt {
		return err
	}
	if fromDir != toDir {
		a, err := b.lookup(ctx, fromDir, from)
		if err != nil {
			return err
		}
		if a.Type == gonfs.FileTypeDirectory && !a.May(c, gonfs.MayWrite) {
			return errAccess // its ".." changes
		}
	}
	return nil
}

// newOwner is who a new file belongs to, and its mode. Only root can give a
// file away. dir is nil for root.
func newOwner(c *gonfs.Cred, dir *gonfs.Attr, set *gonfs.SetFileAttributes, mode uint32) (uid, gid, m uint32) {
	uid, gid = c.UID, c.GID
	if set.SetMode != nil {
		mode = *set.SetMode & 07777
	}
	if c.Root() {
		if set.SetUID != nil {
			uid = *set.SetUID
		}
		if set.SetGID != nil {
			gid = *set.SetGID
		}
	} else if dir.Mode&02000 != 0 && !c.In(dir.GID) {
		mode &^= 02000 // it gets the folder's group
	}
	return uid, gid, mode
}

// maySet checks a SETATTR, and returns what to set. The size isn't in it.
func maySet(c *gonfs.Cred, a *gonfs.Attr, r *gonfs.SetFileAttributes) (meta.Attrs, error) {
	set := meta.Attrs{UID: r.SetUID, GID: r.SetGID}
	if r.SetMtime != nil {
		t := r.SetMtime.UnixNano()
		set.Mtime = &t
	}
	mode, setMode := a.Mode, r.SetMode != nil
	if setMode {
		mode = *r.SetMode & 07777
		if (r.SetUID != nil || r.SetGID != nil) && a.Type != gonfs.FileTypeDirectory {
			mode &^= 06000
		}
	}
	if !c.Root() {
		owner := c.Owns(a)
		gid := a.GID
		if r.SetGID != nil {
			gid = *r.SetGID
		}
		explicit := r.SetMtime != nil && !r.MtimeNow || r.SetAtime != nil && !r.AtimeNow
		now := r.SetMtime != nil && r.MtimeNow || r.SetAtime != nil && r.AtimeNow
		switch {
		case r.SetMode != nil && !owner,
			r.SetUID != nil && !(owner && *r.SetUID == a.UID),
			r.SetGID != nil && !(owner && (gid == a.GID || c.In(gid))):
			return set, errPerm
		case r.SetSize != nil && !a.MayIO(c, gonfs.MayWrite),
			(explicit || now) && !owner && !a.May(c, gonfs.MayWrite):
			return set, errAccess
		case explicit && !owner:
			return set, errPerm
		}
		if r.SetSize != nil {
			if m := withoutSetID(mode); m != mode && !setMode {
				mode, setMode = m, true
			}
		}
		if setMode && !c.In(gid) {
			mode &^= 02000
		}
	}
	if setMode {
		set.Mode = &mode
	}
	return set, nil
}

// withoutSetID is a file's mode after somebody who isn't root changed it.
func withoutSetID(mode uint32) uint32 {
	if mode&0010 != 0 {
		mode &^= 02000
	}
	return mode &^ 04000
}

// permsOf is what the checks need of a file.
func permsOf(i *meta.Inode) *gonfs.Attr {
	return &gonfs.Attr{Mode: i.Mode, UID: i.UID, GID: i.GID}
}
