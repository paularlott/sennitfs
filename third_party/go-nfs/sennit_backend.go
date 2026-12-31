package nfs

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// sennit: added. Everything in the sennit_*.go files is Sennit's.

// Backend is storage in which files are known by a number that stays the same
// whatever happens to their names, on every server of the same storage. With
// Server.Backend set, NFSv3, MOUNT and the NFSv4 operations on files are
// answered by the handlers in sennit_v3.go and sennit_v4.go, which use only
// this interface, and Server.Handler isn't used. NFSv4 open and lock state is
// kept under the file's number, so it follows the file.
//
// What a caller may do is for the Backend to check, except at NFSv4's OPEN of a
// file that is there, which is checked here with Attr.May.
//
// Errors are *NFSStatusError, or taken as NFS3ERR_IO. All methods are called
// from many goroutines.
type Backend interface {
	// Mount finds the folder a path given to MOUNT names.
	Mount(ctx context.Context, path string) (uint64, error)
	// Root is the file number of "/".
	Root() uint64

	Handle(ino uint64) []byte
	FromHandle(h []byte) (uint64, error)

	GetAttr(ctx context.Context, ino uint64) (*Attr, error)
	// Lookup finds a name in a folder; ".." is the folder above.
	Lookup(ctx context.Context, c *Cred, dir uint64, name string) (*Attr, error)
	SetAttr(ctx context.Context, c *Cred, ino uint64, r *SetRequest) (*Attr, error)

	Create(ctx context.Context, c *Cred, dir uint64, name string, r *CreateRequest) (*Made, error)
	Mkdir(ctx context.Context, c *Cred, dir uint64, name string, set *SetFileAttributes) (*Made, error)
	Symlink(ctx context.Context, c *Cred, dir uint64, name, target string, set *SetFileAttributes) (*Made, error)
	// Mknod makes a special file: FileTypeFIFO, FileTypeSocket, or a device, of
	// which rdev is the major and the minor number.
	Mknod(ctx context.Context, c *Cred, dir uint64, name string, t FileType, rdev [2]uint32, set *SetFileAttributes) (*Made, error)
	// Link gives a file one more name.
	Link(ctx context.Context, c *Cred, ino, dir uint64, name string) (*Made, error)
	Remove(ctx context.Context, c *Cred, dir uint64, name string, kind RemoveKind) error
	// Rename returns the change attribute of both folders.
	Rename(ctx context.Context, c *Cred, fromDir uint64, from string, toDir uint64, to string) (uint64, error)

	// Read fills p from off on. The attributes are those of what was read.
	Read(ctx context.Context, c *Cred, ino uint64, p []byte, off uint64) (n int, eof bool, a *Attr, err error)
	// Epoch is to be asked before a WRITE's stateid is checked, and given to
	// Write: state lost in between makes the write fail.
	Epoch() uint64
	// Write returns the write verifier that goes with what it wrote, and
	// the attributes if it has them.
	Write(ctx context.Context, r *WriteRequest) (*Attr, [8]byte, error)
	Commit(ctx context.Context, ino uint64) ([8]byte, error)

	// ReadDir lists at most max entries of a folder after the one a cookie
	// is of, 0 for the start. Cookies are over 2.
	ReadDir(ctx context.Context, c *Cred, dir, cookie uint64, max int) (list []DirEntry, eof bool, err error)
	FSStat(ctx context.Context, ino uint64) (*FSStat, error)
}

// Attr is what is known of a file.
type Attr struct {
	Ino      uint64
	Parent   uint64 // of a folder: the number of the one above
	Type     FileType
	Mode     uint32 // 07777
	UID, GID uint32
	Nlink    uint32
	Rdev     [2]uint32 // of a device: major and minor number
	Size     uint64
	Atime    time.Time
	Mtime    time.Time
	Ctime    time.Time
	Change   uint64
	Target   string // of a symbolic link
}

type DirEntry struct {
	Name   string
	Cookie uint64
	Attr   *Attr
}

type SetRequest struct {
	SetFileAttributes
	// Guard, when not nil, is the ctime the file must have.
	Guard *FileTime
	// NotOpen says that the size is set of a file the caller hasn't open to write,
	// so that the mode has to allow it, to its owner as well. NFSv3 can't say.
	NotOpen bool
}

type CreateHow int

const (
	Unchecked CreateHow = iota // a file that exists is opened, and cut to the size given
	Guarded                    // fails for a name that exists
	Exclusive                  // the same, except for one made with this verifier
)

type CreateRequest struct {
	How      CreateHow
	Set      SetFileAttributes
	Verifier [8]byte
	// Open is what a file that was there is opened for (MayRead, MayWrite), 0
	// in NFSv3, which doesn't say.
	Open uint32
}

// Made is a file, folder or link that was made, or found.
type Made struct {
	Attr *Attr
	New  bool
	// DirChange is the folder's change attribute afterwards, if New.
	DirChange uint64
}

type RemoveKind int

const (
	RemoveFile RemoveKind = iota // anything but a folder
	RemoveDir
	RemoveAny
)

type WriteRequest struct {
	Cred   *Cred
	Ino    uint64
	Off    uint64
	Data   []byte // kept by the backend
	Stable bool
	Epoch  uint64
}

// Cred is who makes a call, as AUTH_SYS says. Known is false for another kind.
type Cred struct {
	Known    bool
	Machine  string
	UID, GID uint32
	GIDs     []uint32
}

func (w *response) cred() *Cred {
	c := w.sentCred()
	if m := w.Server.MapCred; m != nil {
		return m(c)
	}
	return c
}

func (w *response) sentCred() *Cred {
	c := &Cred{}
	if AuthFlavor(w.req.Cred.Flavor) != AuthFlavorUnix {
		return c
	}
	var a struct {
		Stamp    uint32
		Machine  string
		UID, GID uint32
		GIDs     []uint32
	}
	if xdrReadLimited(bytes.NewReader(w.req.Cred.Body), &a, maxAuthBytes) != nil {
		return c
	}
	return &Cred{true, a.Machine, a.UID, a.GID, a.GIDs}
}

// In says whether the caller is in a group.
func (c *Cred) In(gid uint32) bool {
	return c.Known && (c.GID == gid || slices.Contains(c.GIDs, gid))
}

func (c *Cred) Root() bool { return c.Known && c.UID == 0 }

func (c *Cred) Owns(a *Attr) bool { return c.Known && c.UID == a.UID }

const (
	MayExec  = 1
	MayWrite = 2
	MayRead  = 4
)

func (a *Attr) bits(c *Cred) uint32 {
	switch {
	case c.Root():
		return 7
	case c.Owns(a):
		return a.Mode >> 6 & 7
	case c.In(a.GID):
		return a.Mode >> 3 & 7
	}
	return a.Mode & 7
}

// May says whether the mode allows the caller all of what. Root may do anything.
func (a *Attr) May(c *Cred, what uint32) bool { return a.bits(c)&what == what }

// MayOpen is May for opening a file: one that can be run can be opened to read,
// or it couldn't be run.
func (a *Attr) MayOpen(c *Cred, what uint32) bool {
	return a.May(c, what) || what == MayRead && a.May(c, MayExec)
}

// MayIO is MayOpen for READ and WRITE, which come after an open that isn't
// known here. The owner may always: the file may have been opened before a
// chmod, or made with a mode that forbids it.
func (a *Attr) MayIO(c *Cred, what uint32) bool { return c.Owns(a) || a.MayOpen(c, what) }

// MayLock says whether the caller may lock parts of a file: who may read or write
// it may. A client can ask for a lock with no open, or that of another file, so an
// open doesn't show it.
func (a *Attr) MayLock(c *Cred) bool { return a.MayIO(c, MayRead) || a.May(c, MayWrite) }

// Access is what ACCESS answers.
func (a *Attr) Access(c *Cred) uint32 {
	const read, lookup, modify, extend, del, execute = 1, 2, 4, 8, 16, 32
	bits := a.bits(c)
	var out uint32
	if bits&4 != 0 {
		out |= read
	}
	if bits&2 != 0 {
		out |= modify | extend
		if a.Type == FileTypeDirectory {
			out |= del
		}
	}
	if bits&1 != 0 {
		out |= execute
		if a.Type == FileTypeDirectory {
			out |= lookup
		}
	}
	return out
}

const (
	backendFSID = 0x53454e4e4954 // the same on every server
	// backendMaxFile is within what 2^40 chunks of the smallest size hold.
	backendMaxFile = 1 << 52
	backendMaxLink = 1_000_000
)

func (a *Attr) v3() *FileAttribute {
	at := FileTime{uint32(a.Atime.Unix()), uint32(a.Atime.Nanosecond())}
	m := FileTime{uint32(a.Mtime.Unix()), uint32(a.Mtime.Nanosecond())}
	c := FileTime{uint32(a.Ctime.Unix()), uint32(a.Ctime.Nanosecond())}
	return &FileAttribute{Type: a.Type, FileMode: a.Mode & 07777, Nlink: a.Nlink, UID: a.UID, GID: a.GID,
		Filesize: a.Size, Used: a.Size, SpecData: a.Rdev, FSID: backendFSID, Fileid: a.Ino, Atime: at, Mtime: m, Ctime: c}
}

// backendStatus is the NFSv3 status of a Backend's error.
func backendStatus(err error) NFSStatus {
	var e *NFSStatusError
	if errors.As(err, &e) {
		return e.NFSStatus
	}
	return NFSStatusIO
}

// backendHandler returns the handler of a call when there is a Backend, nil for
// one that doesn't touch files.
func (s *Server) backendHandler(r *request) HandleFunc {
	if s.Backend == nil {
		return nil
	}
	switch {
	case r.Prog == mountServiceID && r.Proc == uint32(MountProcMount):
		return backendMount
	case r.Prog == nfsServiceID && r.Vers == 3:
		return backendHandlers[NFSProcedure(r.Proc)]
	}
	return nil
}

func backendMount(ctx context.Context, w *response, _ Handler) error {
	path, err := xdrReadOpaque(w.req.Body)
	if err != nil {
		return err
	}
	ino, err := w.Server.Backend.Mount(ctx, string(path))
	var out bytes.Buffer
	if err != nil {
		st := backendStatus(err)
		if st == NFSStatusJukebox || st == NFSStatusStale {
			st = NFSStatusServerFault // MOUNT has no other
		}
		_ = xdr.Write(&out, st)
		return w.Write(out.Bytes())
	}
	_ = xdr.Write(&out, MountStatusOk)
	_ = xdr.Write(&out, w.Server.Backend.Handle(ino))
	_ = xdr.Write(&out, []AuthFlavor{AuthFlavorUnix, AuthFlavorNull})
	return w.Write(out.Bytes())
}

// ExpireNFSv4State ends every NFSv4 client's lease, as if it hadn't renewed it:
// all stateids are refused, and clients are told that their locks are gone.
func (s *Server) ExpireNFSv4State() {
	sm := s.nfs4State()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for id := range sm.clients {
		sm.expireClientLocked(id)
	}
}

// SweepNFSv4State expires clients that stopped renewing their leases. It
// otherwise happens only when another NFSv4 client asks for something, and
// locks that servers share would stay.
func (s *Server) SweepNFSv4State() {
	sm := s.nfs4State()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.sweepLocked()
}
