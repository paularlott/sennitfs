package nfs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// rootIno is the number of "/", which holds the buckets and is in no bucket.
// The cluster counts up from 1 and won't get there.
const rootIno = 1 << 56

// backend is the cluster as go-nfs wants it. The checks are in perm.go.
type backend struct {
	c       *client.Client
	log     *slog.Logger
	data    *store
	cookies cookies
	// mount says that this is for a mount on this machine. Its kernel checks
	// who may do what, and files that were removed are used on by those who
	// have them open.
	mount bool

	spaceMu sync.Mutex
	space   *space
}

var _ gonfs.Backend = (*backend)(nil)

func (b *backend) Root() uint64 { return rootIno }

const handleMagic = "SNT1"

func (b *backend) Handle(ino uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(handleMagic), ino)
}

func (b *backend) FromHandle(h []byte) (uint64, error) {
	if len(h) != 12 || string(h[:4]) != handleMagic {
		return 0, fail(gonfs.NFSStatusBadHandle, nil)
	}
	return binary.BigEndian.Uint64(h[4:]), nil
}

func (b *backend) Mount(ctx context.Context, path string) (uint64, error) {
	ino := uint64(rootIno)
	for _, n := range strings.Split(path, "/") {
		if n == "" || n == "." {
			continue
		}
		if n == ".." {
			return 0, fail(gonfs.NFSStatusAccess, nil)
		}
		a, err := b.lookup(ctx, ino, n)
		if err != nil {
			return 0, err
		}
		if a.Type != gonfs.FileTypeDirectory {
			return 0, fail(gonfs.NFSStatusNotDir, nil)
		}
		ino = a.Ino
	}
	return ino, nil
}

// inode returns a file that has a name. One that was removed can still be read
// from the cluster for a while, but not over NFS.
func (b *backend) inode(ctx context.Context, ino uint64) (*meta.Inode, error) {
	i, err := b.c.Inode(ctx, ino)
	if err != nil {
		return nil, status(err, true)
	}
	if i.Unlinked != 0 && !b.mount {
		return nil, fail(gonfs.NFSStatusStale, nil)
	}
	return i, nil
}

func (b *backend) GetAttr(ctx context.Context, ino uint64) (*gonfs.Attr, error) {
	if ino == rootIno {
		return b.root(ctx)
	}
	i, err := b.inode(ctx, ino)
	if err != nil {
		return nil, err
	}
	return b.data.attr(i, true), nil
}

// root makes up the attributes of "/". They change with the set of buckets.
func (b *backend) root(ctx context.Context) (*gonfs.Attr, error) {
	l, err := b.c.Buckets(ctx)
	if err != nil {
		return nil, status(err, true)
	}
	h := fnv.New64a()
	newest := int64(0)
	for _, x := range l {
		h.Write(binary.BigEndian.AppendUint32([]byte(x.Name), x.ID))
		newest = max(newest, x.Created)
	}
	sum := h.Sum64()
	t := time.Unix(0, newest/1e6*1e6+int64(sum%1e6)) // tells v3 clients of a bucket removed
	return &gonfs.Attr{Ino: rootIno, Parent: rootIno, Type: gonfs.FileTypeDirectory, Mode: 0755, Nlink: 1, Atime: t, Mtime: t, Ctime: t, Change: sum}, nil
}

func (b *backend) Lookup(ctx context.Context, c *gonfs.Cred, dir uint64, name string) (*gonfs.Attr, error) {
	if _, err := b.folder(ctx, c, dir, gonfs.MayExec); err != nil {
		return nil, err
	}
	return b.lookup(ctx, dir, name)
}

func (b *backend) lookup(ctx context.Context, dir uint64, name string) (*gonfs.Attr, error) {
	if dir == rootIno {
		if name == ".." {
			return b.root(ctx)
		}
		k, err := b.c.Bucket(ctx, name)
		if err != nil {
			return nil, status(err, true)
		}
		return b.GetAttr(ctx, k.Root)
	}
	i, err := b.c.Lookup(ctx, dir, name)
	if err != nil {
		return nil, status(err, true)
	}
	if name == ".." && i.Ino == dir {
		return b.root(ctx)
	}
	return b.data.attr(i, true), nil
}

func (b *backend) SetAttr(ctx context.Context, c *gonfs.Cred, ino uint64, r *gonfs.SetRequest) (*gonfs.Attr, error) {
	if ino == rootIno {
		return nil, errAccess
	}
	a, err := b.GetAttr(ctx, ino)
	if err != nil {
		return nil, err
	}
	if r.Guard != nil && *r.Guard != (gonfs.FileTime{Seconds: uint32(a.Ctime.Unix()), Nseconds: uint32(a.Ctime.Nanosecond())}) {
		return nil, fail(gonfs.NFSStatusNotSync, nil)
	}
	set, err := maySet(c, a, &r.SetFileAttributes)
	if err != nil {
		return nil, err
	}
	if r.SetSize != nil && r.NotOpen && !a.May(c, gonfs.MayWrite) {
		return nil, errAccess
	}
	rest := r.SetFileAttributes
	if r.SetSize != nil {
		i, err := b.truncate(ctx, a, *r.SetSize, set.Mtime)
		if err != nil {
			return nil, err
		}
		a = b.data.attr(i, true)
		set.Mtime, rest.SetMtime = nil, nil
	}
	if set.Mode == nil && set.UID == nil && set.GID == nil && set.Mtime == nil && set.Atime == nil {
		return a, nil
	}
	do := func() (*meta.Inode, error) {
		for range 20 {
			i, err := b.inode(ctx, ino)
			if err != nil {
				return nil, err
			}
			a := b.data.attr(i, true)
			if set, err = maySet(c, a, &rest); err != nil {
				return nil, err
			}
			if sameAttrs(i, &set) {
				return i, nil
			}
			i, err = b.c.SetAttr(ctx, &meta.SetAttr{Ino: ino, Attrs: set, IfVersion: a.Change / changeStep})
			if meta.CodeOf(err) != meta.Changed {
				return i, err
			}
		}
		return nil, fail(gonfs.NFSStatusJukebox, nil)
	}
	var i *meta.Inode
	if a.Type == gonfs.FileTypeRegular && (set.Mtime != nil || set.Mode != nil && *set.Mode&06000 != 0) {
		// Data saved later would set another time, and take setuid away.
		i, err = b.data.change(ctx, ino, do)
	} else {
		i, err = do()
	}
	if err != nil {
		return nil, status(err, true)
	}
	b.data.changed(i)
	return b.data.attr(i, true), nil
}

// sameAttrs says whether setting attributes would change nothing, but the time
// of the last change. Copying tools set much that is so already.
func sameAttrs(i *meta.Inode, s *meta.Attrs) bool {
	if (s.UID != nil || s.GID != nil) && i.Mode&06000 != 0 {
		return false // it loses those bits
	}
	return (s.Mode == nil || *s.Mode == i.Mode) && (s.UID == nil || *s.UID == i.UID) &&
		(s.GID == nil || *s.GID == i.GID) && (s.Mtime == nil || *s.Mtime == i.Mtime) && (s.Atime == nil || *s.Atime == i.AccessTime())
}

func (b *backend) truncate(ctx context.Context, a *gonfs.Attr, size uint64, mtime *int64) (*meta.Inode, error) {
	switch {
	case a.Type == gonfs.FileTypeDirectory:
		return nil, fail(gonfs.NFSStatusIsDir, nil)
	case a.Type != gonfs.FileTypeRegular:
		return nil, fail(gonfs.NFSStatusInval, nil)
	case size > 1<<52:
		return nil, fail(gonfs.NFSStatusFBig, nil)
	}
	t := int64(0) // now
	if mtime != nil {
		t = *mtime
	}
	return b.data.change(ctx, a.Ino, func() (*meta.Inode, error) { return b.c.Truncate(ctx, a.Ino, int64(size), t) })
}

// make makes something. Whether the name was free is for the cluster to say,
// which answers one of those asking at once, on whatever servers.
func (b *backend) make(ctx context.Context, r *meta.Make) (*gonfs.Made, error) {
	if r.Verf == "" {
		r.Verf = rand.Text()
	}
	i, err := b.c.Make(ctx, r)
	var u *client.Unknown
	if errors.As(err, &u) && ctx.Err() == nil {
		i, err = b.c.Make(ctx, r) // by its verifier it finds what it made
	}
	if err != nil {
		return nil, err
	}
	// The folder was changed by the same entry of the log.
	return &gonfs.Made{Attr: b.data.attr(i, true), New: true, DirChange: i.Version * changeStep}, nil
}

// inRoot is the answer to making something beside the buckets.
func (b *backend) inRoot(ctx context.Context, name string) error {
	if _, err := b.lookup(ctx, rootIno, name); err == nil {
		return fail(gonfs.NFSStatusExist, nil)
	}
	return errAccess
}

func (b *backend) Create(ctx context.Context, c *gonfs.Cred, dir uint64, name string, r *gonfs.CreateRequest) (*gonfs.Made, error) {
	for range 20 {
		if r.How == gonfs.Unchecked { // often it is there
			a, err := b.Lookup(ctx, c, dir, name)
			if err == nil {
				return b.existing(ctx, c, a, r)
			}
			if codeOf(err) != gonfs.NFSStatusNoEnt {
				return nil, err
			}
		}
		if dir == rootIno {
			return nil, b.inRoot(ctx, name)
		}
		d, err := b.mayAdd(ctx, c, dir, name)
		if err != nil {
			if r.How == gonfs.Unchecked && codeOf(err) == gonfs.NFSStatusExist {
				continue
			}
			return nil, err
		}
		uid, gid, mode := newOwner(c, d, &r.Set, 0644)
		mk := &meta.Make{Parent: dir, Name: name, Kind: meta.File, Mode: mode, UID: uid, GID: gid}
		if r.How == gonfs.Exclusive {
			// The file remembers the client's verifier, so if it asks again, here
			// or elsewhere, it gets the file it made. Verifiers of Linux are the
			// time and a process: two machines can have the same. The client sets
			// the mode next.
			h := sha256.New()
			h.Write(r.Verifier[:])
			h.Write(binary.BigEndian.AppendUint32([]byte(c.Machine), c.UID))
			mk.Verf, mk.Mode = hex.EncodeToString(h.Sum(nil)[:16]), 0
		}
		m, err := b.make(ctx, mk)
		if r.How == gonfs.Unchecked && meta.CodeOf(err) == meta.Exists {
			continue // another made it just now
		}
		if err != nil {
			return nil, status(err, r.How != gonfs.Guarded)
		}
		more := gonfs.SetFileAttributes{SetMtime: r.Set.SetMtime, SetAtime: r.Set.SetAtime}
		if r.Set.SetSize != nil && *r.Set.SetSize > 0 {
			more.SetSize = r.Set.SetSize
		}
		if more != (gonfs.SetFileAttributes{}) {
			if m.Attr, err = b.SetAttr(ctx, c, m.Attr.Ino, &gonfs.SetRequest{SetFileAttributes: more}); err != nil {
				return nil, fail(gonfs.NFSStatusIO, err) // asking again would find the file
			}
		}
		return m, nil
	}
	return nil, fail(gonfs.NFSStatusJukebox, nil)
}

// existing is Create for a name that is there. Of what to set only the size
// applies.
func (b *backend) existing(ctx context.Context, c *gonfs.Cred, a *gonfs.Attr, r *gonfs.CreateRequest) (*gonfs.Made, error) {
	if a.Type != gonfs.FileTypeRegular {
		return &gonfs.Made{Attr: a}, nil
	}
	may, size := false, r.Set.SetSize
	if r.Open != 0 {
		want := r.Open
		if size != nil && *size > 0 {
			size = nil // NFSv4 has a file that is there emptied, or left as it is
		}
		if size != nil {
			want |= gonfs.MayWrite
		}
		may = a.MayOpen(c, want)
	} else {
		// NFSv3 doesn't say what it opens the file for. READ and WRITE are
		// checked when they come. The owner may be asking again for a file
		// just made with a mode that forbids writing.
		may = a.MayIO(c, gonfs.MayWrite) || size == nil && a.MayIO(c, gonfs.MayRead)
	}
	if !may {
		return nil, errAccess
	}
	if size != nil {
		var err error
		if a, err = b.SetAttr(ctx, c, a.Ino, &gonfs.SetRequest{SetFileAttributes: gonfs.SetFileAttributes{SetSize: size}}); err != nil {
			return nil, err
		}
	}
	return &gonfs.Made{Attr: a}, nil
}

func (b *backend) Mkdir(ctx context.Context, c *gonfs.Cred, dir uint64, name string, set *gonfs.SetFileAttributes) (*gonfs.Made, error) {
	return b.other(ctx, c, set, &meta.Make{Parent: dir, Name: name, Kind: meta.Dir, Mode: 0755})
}

func (b *backend) Symlink(ctx context.Context, c *gonfs.Cred, dir uint64, name, target string, set *gonfs.SetFileAttributes) (*gonfs.Made, error) {
	if len(target) > 4096 {
		return nil, fail(gonfs.NFSStatusNameTooLong, nil)
	}
	return b.other(ctx, c, set, &meta.Make{Parent: dir, Name: name, Kind: meta.Symlink, Target: target})
}

// Mknod makes a file that only the client's kernel gives a meaning. Devices are
// for root alone, as a device's number is a way around what files allow.
func (b *backend) Mknod(ctx context.Context, c *gonfs.Cred, dir uint64, name string, t gonfs.FileType, rdev [2]uint32, set *gonfs.SetFileAttributes) (*gonfs.Made, error) {
	r := &meta.Make{Parent: dir, Name: name, Mode: 0644}
	switch t {
	case gonfs.FileTypeFIFO:
		r.Kind = meta.Fifo
	case gonfs.FileTypeSocket:
		r.Kind = meta.Socket
	case gonfs.FileTypeCharacter:
		r.Kind = meta.CharDev
	case gonfs.FileTypeBlock:
		r.Kind = meta.BlockDev
	default:
		return nil, fail(gonfs.NFSStatusBadType, nil)
	}
	if r.Kind.Device() {
		if !c.Root() {
			return nil, errPerm
		}
		r.Rdev = uint64(rdev[0])<<32 | uint64(rdev[1])
	}
	return b.other(ctx, c, set, r)
}

func (b *backend) Link(ctx context.Context, c *gonfs.Cred, ino, dir uint64, name string) (*gonfs.Made, error) {
	if ino == rootIno {
		return nil, fail(gonfs.NFSStatusIsDir, nil)
	}
	if dir == rootIno {
		return nil, b.inRoot(ctx, name)
	}
	if _, err := b.mayAdd(ctx, c, dir, name); err != nil {
		return nil, err
	}
	i, err := b.link(ctx, ino, dir, name)
	if err != nil {
		return nil, status(err, false)
	}
	b.data.changed(i)
	return &gonfs.Made{Attr: b.data.attr(i, true), New: true, DirChange: i.Version * changeStep}, nil
}

func (b *backend) link(ctx context.Context, ino, dir uint64, name string) (*meta.Inode, error) {
	i, err := b.c.Link(ctx, ino, dir, name)
	var u *client.Unknown
	if errors.As(err, &u) && ctx.Err() == nil {
		if i, err = b.c.Link(ctx, ino, dir, name); meta.CodeOf(err) == meta.Exists {
			// The first may have been made.
			if x, e := b.c.Lookup(ctx, dir, name); e == nil && x.Ino == ino {
				return x, nil
			}
		}
	}
	return i, err
}

// other makes a folder, a symbolic link or a special file.
func (b *backend) other(ctx context.Context, c *gonfs.Cred, set *gonfs.SetFileAttributes, r *meta.Make) (*gonfs.Made, error) {
	if r.Parent == rootIno {
		return nil, b.inRoot(ctx, r.Name)
	}
	d, err := b.mayAdd(ctx, c, r.Parent, r.Name)
	if err != nil {
		return nil, err
	}
	r.UID, r.GID, r.Mode = newOwner(c, d, set, r.Mode)
	m, err := b.make(ctx, r)
	return m, status(err, false)
}

func (b *backend) Remove(ctx context.Context, c *gonfs.Cred, dir uint64, name string, kind gonfs.RemoveKind) error {
	if dir == rootIno {
		return errAccess
	}
	if err := b.mayTake(ctx, c, dir, name); err != nil {
		return err
	}
	err := b.c.Remove(ctx, dir, name, kind == gonfs.RemoveDir)
	if kind == gonfs.RemoveAny && meta.CodeOf(err) == meta.IsDir {
		err = b.c.Remove(ctx, dir, name, true)
	}
	return status(err, false)
}

func (b *backend) Rename(ctx context.Context, c *gonfs.Cred, fromDir uint64, from string, toDir uint64, to string) (uint64, error) {
	if fromDir == rootIno || toDir == rootIno {
		return 0, errAccess
	}
	if err := b.mayRename(ctx, c, fromDir, from, toDir, to); err != nil {
		return 0, err
	}
	i, err := b.c.Rename(ctx, &meta.Rename{FromParent: fromDir, FromName: from, ToParent: toDir, ToName: to})
	if err != nil {
		return 0, status(err, false)
	}
	return i.Version * changeStep, nil
}

func (b *backend) Read(ctx context.Context, c *gonfs.Cred, ino uint64, p []byte, off uint64) (int, bool, *gonfs.Attr, error) {
	n, i, err := b.read(ctx, c, ino, p, off)
	if err != nil {
		return 0, false, nil, err
	}
	a := b.data.attr(i, false)
	return n, off+uint64(n) >= a.Size, a, nil
}

// read says how much it read, and of which file.
func (b *backend) read(ctx context.Context, c *gonfs.Cred, ino uint64, p []byte, off uint64) (int, *meta.Inode, error) {
	if ino == rootIno {
		return 0, nil, fail(gonfs.NFSStatusIsDir, nil)
	}
	if off > 1<<62 {
		p, off = nil, 1<<62
	}
	// What isn't saved yet is looked at first: what goes from here meanwhile is
	// found where it was saved.
	l, end, ok := b.data.held(ino, off, uint64(len(p)))
	if !ok {
		if err := b.data.flushFile(ino); err != nil {
			return 0, nil, err
		}
	}
	var n int
	var i *meta.Inode
	var err error
	if len(p) > 0 && client.Covers(l, int64(len(p))) {
		i, err = b.c.Inode(ctx, ino)
	} else {
		n, i, err = b.c.ReadAt(ctx, ino, p, int64(off))
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, nil, status(err, true)
	}
	if i.Unlinked != 0 && !b.mount {
		return 0, nil, fail(gonfs.NFSStatusStale, nil)
	}
	if !permsOf(i).MayIO(c, gonfs.MayRead) {
		return 0, nil, errAccess
	}
	if to := int(min(max(end, off)-off, uint64(len(p)))); to > n {
		clear(p[n:to]) // nobody wrote there but for what follows
		n = to
	}
	for _, x := range l {
		copy(p[x.Off:], x.Data)
	}
	return n, i, nil
}

func (b *backend) Epoch() uint64 { return b.data.currentEpoch() }

func (b *backend) Write(ctx context.Context, r *gonfs.WriteRequest) (*gonfs.Attr, [8]byte, error) {
	if r.Ino == rootIno {
		return nil, [8]byte{}, fail(gonfs.NFSStatusIsDir, nil)
	}
	i, verf, err := b.data.write(ctx, r)
	if err != nil || i == nil {
		return nil, verf, err
	}
	return b.data.attr(i, true), verf, nil
}

func (b *backend) Commit(ctx context.Context, ino uint64) ([8]byte, error) {
	return b.data.commit(ctx, ino)
}

// ---- folders

// cookies remembers which entry a cookie is of. Without it an entry is looked
// for by going through the folder.
type cookies struct {
	mu       sync.Mutex
	now, old map[uint64]string
}

// cookie is made from an entry's key, so that it is the same on every server.
func cookie(key string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(key))
	return max(h.Sum64()>>1, 3) // some clients take it as signed
}

func (c *cookies) put(k uint64, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.now == nil || len(c.now) > 200_000 {
		c.now, c.old = map[uint64]string{}, c.now
	}
	c.now[k] = key
}

func (c *cookies) get(k uint64) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if key, ok := c.now[k]; ok {
		return key, true
	}
	key, ok := c.old[k]
	return key, ok
}

const dirPage = 2000 // the most the cluster gives at once

func (b *backend) ReadDir(ctx context.Context, c *gonfs.Cred, dir, after uint64, most int) (list []gonfs.DirEntry, eof bool, err error) {
	if _, err := b.folder(ctx, c, dir, gonfs.MayRead); err != nil {
		return nil, false, err
	}
	if dir == rootIno {
		return b.buckets(ctx, after, most)
	}
	key := ""
	if after != 0 {
		ok := false
		if key, ok = b.cookies.get(after); !ok {
			if key, err = b.find(ctx, dir, after); err != nil {
				return nil, false, err
			}
		}
	}
	if most > dirPage {
		most -= most % dirPage // whole pages, as only those are fetched ahead
	}
	for len(list) < most {
		p, err := b.c.ReadDir(ctx, dir, key, min(most-len(list), dirPage))
		if err != nil {
			return nil, false, status(err, true)
		}
		for _, i := range p.List {
			key = i.EntryKey()
			k := cookie(key)
			b.cookies.put(k, key)
			list = append(list, gonfs.DirEntry{Name: i.Name, Cookie: k, Attr: b.data.attr(i, true)})
		}
		if !p.More || len(p.List) == 0 {
			return list, true, nil
		}
	}
	return list, false, nil
}

// find looks for the entry of a cookie that another server gave out, or this
// one long ago. If the entry was removed since, the listing starts again:
// entries that come twice are better than some that never do.
func (b *backend) find(ctx context.Context, dir, want uint64) (string, error) {
	key := ""
	for {
		p, err := b.c.ReadDir(ctx, dir, key, dirPage)
		if err != nil {
			return "", status(err, true)
		}
		for _, i := range p.List {
			if key = i.EntryKey(); cookie(key) == want {
				return key, nil
			}
		}
		if !p.More || len(p.List) == 0 {
			b.log.Debug("a folder is listed again from the start", "folder", dir)
			return "", nil
		}
	}
}

// buckets lists "/", in order of the cookies.
func (b *backend) buckets(ctx context.Context, after uint64, most int) (list []gonfs.DirEntry, eof bool, err error) {
	l, err := b.c.Buckets(ctx)
	if err != nil {
		return nil, false, status(err, true)
	}
	l = slices.DeleteFunc(l, func(k *meta.Bucket) bool { return cookie(k.Name) <= after })
	slices.SortFunc(l, func(x, y *meta.Bucket) int {
		if cookie(x.Name) < cookie(y.Name) {
			return -1
		}
		return 1
	})
	for _, k := range l {
		if len(list) == most {
			return list, false, nil
		}
		a, err := b.GetAttr(ctx, k.Root)
		if codeOf(err) == gonfs.NFSStatusStale && err != nil {
			continue // removed just now
		}
		if err != nil {
			return nil, false, err
		}
		list = append(list, gonfs.DirEntry{Name: k.Name, Cookie: cookie(k.Name), Attr: a})
	}
	return list, true, nil
}

// ---- space

type space struct {
	at          time.Time
	total, free uint64
	machines    map[string]uint64 // what is free on each
	buckets     map[uint32]*meta.Bucket
}

// FSStat adds up the disks. In a bucket it is what fits, given its copies
// and quota.
func (b *backend) FSStat(ctx context.Context, ino uint64) (*gonfs.FSStat, error) {
	s, err := b.spaceNow(ctx)
	if err != nil {
		return nil, err
	}
	total, free := s.total, s.free
	if ino != rootIno {
		i, err := b.inode(ctx, ino)
		if err != nil {
			return nil, err
		}
		if k := s.buckets[i.Bucket]; k != nil {
			n := uint64(max(k.Copies, 1))
			total, free = total/n, fits(s.machines, n)
			if k.Quota > 0 && k.Quota < total {
				total, free = k.Quota, min(free, uint64(max(int64(k.Quota)-k.Bytes-k.OldBytes, 0)))
			}
		}
	}
	const files = 1 << 40 // there is no limit
	return &gonfs.FSStat{TotalSize: total, FreeSize: free, AvailableSize: free,
		TotalFiles: files, FreeFiles: files, AvailableFiles: files}, nil
}

// fits is how much there is room for in n copies, each on a machine of its own.
// A large disk beside small ones can't be used up then.
func fits(machines map[string]uint64, n uint64) uint64 {
	l := slices.Sorted(maps.Values(machines))
	n = min(n, uint64(len(l)))
	if n == 0 {
		return 0
	}
	sum := uint64(0)
	for _, x := range l {
		sum += x
	}
	// A machine with more than its share has one of the copies of everything, and
	// the others have to do for the rest.
	for ; n > 1 && l[len(l)-1] > sum/n; n-- {
		sum -= l[len(l)-1]
		l = l[:len(l)-1]
	}
	return sum / n
}

func (b *backend) spaceNow(ctx context.Context) (*space, error) {
	b.spaceMu.Lock()
	defer b.spaceMu.Unlock()
	if b.space != nil && time.Since(b.space.at) < 10*time.Second {
		return b.space, nil
	}
	st, err := b.c.Status(ctx)
	if err != nil {
		return nil, status(err, true)
	}
	l, err := b.c.Buckets(ctx)
	if err != nil {
		return nil, status(err, true)
	}
	s := &space{at: time.Now(), buckets: map[uint32]*meta.Bucket{}, machines: map[string]uint64{}}
	for _, v := range st.Servers {
		for _, d := range v.DiskStats {
			if v.Up && d.Up {
				s.total += d.Total
				s.free += d.Free
				if !v.Draining && !slices.Contains(v.DrainDisks, d.ID) {
					s.machines[v.Machine] += d.Free
				}
			}
		}
	}
	for _, k := range l {
		s.buckets[k.ID] = k
	}
	b.space = s
	return s, nil
}
