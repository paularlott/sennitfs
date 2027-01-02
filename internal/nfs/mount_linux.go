package nfs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	gonfs "github.com/willscott/go-nfs"
	"golang.org/x/sys/unix"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/timing"
)

// Mount is the cluster mounted on this machine through FUSE. It does what an
// NFS server and the kernel's NFS client do together, in fewer steps.
//
// Making, renaming, removing and closing a file return once the cluster has it,
// except for new files in a folder that this mount holds: those are made here
// and saved complete, some milliseconds after they are closed. fsync saves at
// once, and so does anybody else looking (see client.Draft). To other files,
// what is written waits for close, fsync or two seconds, and the owner, mode and
// time given to a file made just now for its next save or rename.
//
// The kernel checks who may do what. It keeps files' names and attributes for as
// long as this machine is in contact with the masters (see client.Keeps), and is
// told of what others change a moment after they did. That a name isn't there, and
// what folders are called, it asks again after kernelKeeps. Opening a file looks at
// it anew, and so does taking a lock that the masters give.
type Mount struct {
	fuse.RawFileSystem
	b      *backend
	c      *client.Client
	data   *store
	locks  *locks
	log    *slog.Logger
	at     string
	root   uint64 // the file number of what is mounted
	srv    *fuse.Server
	cancel context.CancelFunc
	ctx    context.Context
	wg     sync.WaitGroup
	once   sync.Once
	gone   chan struct{} // closed once it is unmounted
	err    error
	id     string // of this mount, as the owner of locks

	other  func() *client.Client
	jobs   chan struct{}      // room for those of users at once
	roots  chan struct{}      // and those of root
	theirs map[uint32]*theirs // the jobs of each user
	// targets are the folders that users showed they can write in, for Clone.
	targets map[string]target
	dev     string // as in mountinfo
	// starting is while this process looks into its own mount. If it had to wait
	// for a master there, nothing could end it, not even SIGKILL.
	starting atomic.Bool

	next    atomic.Uint64
	handles sync.Map // number: *handle

	mu sync.Mutex
	// pages has the version of the content that the kernel has pages of.
	pages map[uint64]uint64
	lists map[uint64]listed // the same for folders
	// tell is for the kernel, which has to forget it, and left what it is being told
	// of now, a round at a time. The value says whether that goes for content too.
	tell, left map[note]bool
	told       chan struct{}
	rounds     uint64
	round      chan struct{} // closed after each
	// telling is what it is being told of, and toldIt is closed after that.
	telling note
	toldIt  chan struct{}
}

// listed is a folder as it was when the kernel began to list it, and when that was.
type listed struct {
	version uint64
	at      time.Time
}

type note struct {
	ino  uint64
	name string // of an entry of the folder ino, else ino itself
}

type handle struct {
	ino uint64
	f   *file

	mu    sync.Mutex
	owner map[string]bool // who took locks by it
	// broken is set when those were lost. Whoever has it open thinks to have
	// them still, so nothing more is written by it until they are given up.
	broken bool

	// A folder's, as listed last.
	list []gonfs.DirEntry
	from uint64 // the cookie before the first of list
	eof  bool

	made uint64 // the folder it made its file in
	word string // for the folder, in targets
	job  *job
}

func (h *handle) isBroken() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.broken
}

var (
	tLookup      = timing.Of("fuse lookup")
	tMkdir       = timing.Of("fuse mkdir")
	tSymlink     = timing.Of("fuse symlink")
	tReadlink    = timing.Of("fuse readlink")
	tLink        = timing.Of("fuse link")
	tUnlink      = timing.Of("fuse unlink")
	tRmdir       = timing.Of("fuse rmdir")
	tRename      = timing.Of("fuse rename")
	tGetAttr     = timing.Of("fuse getattr")
	tSetAttr     = timing.Of("fuse setattr")
	tOpen        = timing.Of("fuse open")
	tCreate      = timing.Of("fuse create")
	tRead        = timing.Of("fuse read")
	tWrite       = timing.Of("fuse write")
	tFlush       = timing.Of("fuse flush")
	tFsync       = timing.Of("fuse fsync")
	tFallocate   = timing.Of("fuse fallocate")
	tRelease     = timing.Of("fuse release")
	tSetLk       = timing.Of("fuse setlk")
	tSetLkw      = timing.Of("fuse setlkw")
	tOpenDir     = timing.Of("fuse opendir")
	tReadDir     = timing.Of("fuse readdir")
	tReadDirPlus = timing.Of("fuse readdirplus")
)

const kernelKeeps = time.Second

var local = &gonfs.Cred{Known: true} // root: the kernel has checked

// newMount mounts. ready is called before anybody can use it.
func newMount(c *client.Client, o MountOptions, ready func(*Mount)) (*Mount, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.MaxDirty <= 0 {
		o.MaxDirty = 256 << 20
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Mount{RawFileSystem: fuse.NewDefaultRawFileSystem(), c: c, log: o.Logger, ctx: ctx, cancel: cancel,
		at: o.At, id: "mount " + strconv.FormatInt(time.Now().UnixNano(), 36), pages: map[uint64]uint64{}, lists: map[uint64]listed{}, tell: map[note]bool{}, round: make(chan struct{}), other: o.other, jobs: make(chan struct{}, 4), roots: make(chan struct{}, 4), theirs: map[uint32]*theirs{}, targets: map[string]target{}, told: make(chan struct{}, 1)}
	m.locks = newLocks(ctx, c, o.Logger)
	m.data = newStore(ctx, c, o.Logger, o.MaxDirty, m.locks.held)
	m.data.saved = m.saved
	m.data.journals = o.Journals
	m.locks.flush = m.data.safe
	m.b = &backend{c: c, log: o.Logger, data: m.data, mount: true}
	var err error
	if m.root, err = m.b.Mount(ctx, o.Path); err != nil {
		cancel()
		return nil, err
	}
	// What a mount that was killed left behind. The kernel may have the folder's
	// attributes, but never answers this by itself.
	there := make(chan error, 1)
	go func() { there <- unix.Statfs(o.At, new(unix.Statfs_t)) }()
	select {
	case err := <-there:
		if errors.Is(err, unix.ENOTCONN) {
			unix.Unmount(o.At, unix.MNT_DETACH)
		}
	case <-time.After(10 * time.Second):
		// If it was killed while the kernel dropped pages that were being written,
		// the kernel waits for it for ever. Only force ends that, and it may be
		// one that is alive.
		cancel()
		return nil, fmt.Errorf("what is mounted at %s doesn't answer: if its process is dead, run umount -f %s, which ends it even if it says that it is busy", o.At, o.At)
	}
	if real, err := filepath.EvalSymlinks(o.At); err == nil {
		m.at = real // as mountinfo has it
	}
	ready(m)
	m.starting.Store(true)
	m.srv, err = fuse.NewServer(m, o.At, &fuse.MountOptions{
		AllowOther: true, DirectMount: true, FsName: "sennit:/" + o.Path, Name: "sennit",
		Options: []string{"default_permissions"}, EnableLocks: true, DisableXAttrs: true, DisableSplice: true,
		MaxWrite: 1 << 20, MaxBackground: 64, ExtraCapabilities: fuse.CAP_IOCTL_DIR | // and not READDIRPLUS_AUTO: ls -l of a large folder would ask for each file
			fuse.CAP_ASYNC_DIO, // or the disk of a virtual machine is read and written one block after another
		Logger: slog.NewLogLogger(o.Logger.Handler(), slog.LevelWarn),
	})
	if err != nil {
		cancel()
		return nil, err
	}
	m.wg.Go(func() { m.data.run(ctx) })
	m.wg.Go(func() { m.data.saveDrafts(ctx) })
	m.wg.Go(m.notify)
	m.wg.Go(func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				m.locks.again()
			case <-ctx.Done():
				return
			}
		}
	})
	m.gone = make(chan struct{})
	go func() {
		m.srv.Serve()
		close(m.gone)
	}()
	err = m.srv.WaitMount()
	m.starting.Store(false)
	if err != nil {
		m.Close()
		return nil, err
	}
	m.readAhead()
	return m, nil
}

// readAhead has the kernel ask for more at once when a file is read in order,
// 1 MiB and not 128 KiB. It works without, only slower.
func (m *Mount) readAhead() {
	dev, err := deviceAt(m.at)
	if err == nil {
		m.mu.Lock()
		m.dev = dev
		m.mu.Unlock()
		err = os.WriteFile("/sys/class/bdi/"+dev+"/read_ahead_kb", []byte("1024"), 0)
	}
	if err != nil {
		m.log.Info("the kernel's read-ahead stays as it is", "error", err)
	}
}

// deviceAt returns the number of the device that is mounted at a path, without
// asking the file system there.
func deviceAt(at string) (dev string, err error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	for l := range strings.Lines(string(b)) {
		if f := strings.Fields(l); len(f) > 5 && Unescape(f[4]) == at {
			dev = f[2] // of several the last is on top
		}
	}
	if dev == "" {
		return "", fmt.Errorf("%s isn't in the list of mounts", at)
	}
	return dev, nil
}

// Wait returns when it was unmounted.
func (m *Mount) Wait() { <-m.gone }

// Close unmounts, and saves what is still held.
func (m *Mount) Close() error {
	m.once.Do(func() {
		m.data.lock()
		m.data.noDrafts = true
		m.data.mu.Unlock()
		var err error
		select {
		case <-m.gone:
		default:
			err = m.srv.Unmount()
		}
		if err != nil {
			// Somebody is using it. They keep what they have open until they
			// end, but it won't work any more.
			m.log.Warn("still in use", "error", err)
			m.err = errors.Join(m.data.flushAll(), m.c.SettleAll(m.ctx))
			m.cancel()
			return
		}
		m.err = errors.Join(m.data.flushAll(), m.c.SettleAll(m.ctx))
		m.cancel()
		m.wg.Wait()
	})
	return m.err
}

func (m *Mount) String() string { return "sennit" }

// ---- what the kernel keeps

// Touched is to be called when another client changed something.
func (m *Mount) Touched(kind meta.KeyKind, ino uint64, name string) {
	switch kind {
	case meta.KeyInode, meta.KeyHeld:
		name = ""
	case meta.KeyEntry:
	default:
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if name == "" {
		delete(m.pages, ino)
		delete(m.lists, ino)
	}
	m.toTell(note{ino, name}, true)
}

// toTell is with m.mu held. Nothing is ever left out, as the kernel would have it
// for long.
func (m *Mount) toTell(n note, content bool) {
	m.tell[n] = content || m.tell[n]
	select {
	case m.told <- struct{}{}:
	default:
	}
}

// Stale is to be called with what client.Keeps said yes to and doesn't any more.
func (m *Mount) Stale(l []client.Known) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range l {
		m.toTell(note{k.Ino, k.Name}, false)
	}
}

// Forgot is to be called when it isn't known what others changed.
func (m *Mount) Forgot() {
	m.data.Doubt()
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.pages)
}

// Sealed is to be called when the journal of a file was taken away.
func (m *Mount) Sealed(ino, at uint64) { m.data.Sealed(ino, at) }

// notify tells the kernel. It can have to wait there for requests that are
// being answered here, so nothing may wait for it for long, but see reread.
//
// An answer that was on its way meanwhile can have the kernel keep a name that it
// was just told to forget. So it is told of names again a second later.
func (m *Mount) notify() {
	var now, before []note
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.told:
		case <-t.C:
			for _, n := range before {
				m.srv.EntryNotify(m.node(n.ino), n.name)
			}
			now, before = nil, now
			continue
		case <-m.ctx.Done():
			return
		}
		for {
			m.mu.Lock()
			if len(m.left) == 0 {
				m.left, m.tell = m.tell, map[note]bool{}
			}
			if len(m.left) == 0 {
				m.mu.Unlock()
				break
			}
			var n note
			var content bool
			for n, content = range m.left {
				break
			}
			delete(m.left, n)
			done := make(chan struct{})
			m.telling, m.toldIt = n, done
			m.mu.Unlock()
			switch {
			case n.name != "":
				if m.srv.EntryNotify(m.node(n.ino), n.name) == fuse.OK { // it had it
					now = append(now, n)
				}
			case content:
				m.srv.InodeNotify(m.node(n.ino), 0, 0)
			default:
				m.srv.InodeNotify(m.node(n.ino), -1, 0)
			}
			m.mu.Lock()
			m.telling = note{}
			m.roundOver()
			m.mu.Unlock()
			close(done)
		}
	}
}

// roundOver is to be called when something of left is done. m.mu is held.
func (m *Mount) roundOver() {
	if len(m.left) == 0 && m.telling == (note{}) {
		m.rounds++
		close(m.round)
		m.round = make(chan struct{})
	}
}

// knows returns once the kernel was told of all that is to be told now, or after a
// second.
func (m *Mount) knows() {
	m.mu.Lock()
	defer m.mu.Unlock()
	until := m.rounds
	if len(m.left) > 0 || m.telling != (note{}) {
		until++
	}
	if len(m.tell) > 0 {
		until++
	}
	end := time.Now().Add(time.Second)
	for m.rounds < until && time.Now().Before(end) {
		round := m.round
		m.mu.Unlock()
		select {
		case <-round:
		case <-time.After(time.Until(end)):
		case <-m.ctx.Done():
		}
		m.mu.Lock()
		if m.ctx.Err() != nil {
			return
		}
	}
}

// reread has the kernel ask anew for a file somebody just got a lock on. here is
// as from client.TakeLock: what the kernel has is good then, unless others
// changed the file without a lock and it is still to be told.
//
// It isn't told again by notify afterwards. When it is told while it waits for
// a file's attributes it doesn't believe the answer, and goes by the size the
// file had before: the end of what the last one wrote would be missing.
func (m *Mount) reread(ino uint64, here bool) {
	n := note{ino: ino}
	m.mu.Lock()
	busy := m.telling == n
	done := m.toldIt
	_, soon := m.tell[n]
	_, next := m.left[n]
	if here && !busy && !soon && !next {
		m.mu.Unlock()
		return
	}
	delete(m.tell, n)
	if delete(m.left, n); next {
		m.roundOver()
	}
	m.mu.Unlock()
	if busy {
		<-done // as long as the one below may take
	}
	m.srv.InodeNotify(m.node(ino), 0, 0)
	if !here {
		m.knows() // names too: of a journal beside the file, for one
	}
}

// BeforeGive is to be called before the locks of a file are given back: see
// client.Config. The kernel isn't told anything, for the reason that reread has.
func (m *Mount) BeforeGive(ctx context.Context, ino uint64) error {
	if err := m.data.safe(ino); err != nil && codeOf(err) != gonfs.NFSStatusStale {
		return err
	}
	return nil
}

// saved keeps the kernel's pages good after a change made here: it has them
// with what was written, unless another changed the file as well.
func (m *Mount) saved(before, after *meta.Inode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pages[before.Ino] == before.Data {
		m.pages[before.Ino] = after.Data
	}
}

// The kernel's number of what is mounted is 1. The file with that number in the
// cluster gets another here.
const one = 1 << 57

func (m *Mount) node(ino uint64) uint64 {
	switch ino {
	case m.root:
		return fuse.FUSE_ROOT_ID
	case fuse.FUSE_ROOT_ID:
		return one
	}
	return ino
}

func (m *Mount) ino(node uint64) uint64 {
	switch node {
	case fuse.FUSE_ROOT_ID:
		return m.root
	case one:
		return fuse.FUSE_ROOT_ID
	}
	return node
}

func (m *Mount) attr(a *gonfs.Attr, out *fuse.Attr) {
	*out = fuse.Attr{Ino: m.node(a.Ino), Size: a.Size, Blocks: (a.Size + 511) / 512, Mode: a.Mode & 07777, Nlink: a.Nlink,
		Owner: fuse.Owner{Uid: a.UID, Gid: a.GID}, Blksize: 1 << 20}
	out.Mode |= typeBits(a.Type)
	if a.Type == gonfs.FileTypeCharacter || a.Type == gonfs.FileTypeBlock {
		// As the kernel packs it: 12 bits of the major number are within the minor's.
		major, minor := a.Rdev[0], a.Rdev[1]
		out.Rdev = minor&0xff | major<<8&0xfff00 | minor<<12&0xfff00000
	}
	out.SetTimes(&a.Atime, &a.Mtime, &a.Ctime)
}

func typeBits(t gonfs.FileType) uint32 {
	switch t {
	case gonfs.FileTypeDirectory:
		return syscall.S_IFDIR
	case gonfs.FileTypeLink:
		return syscall.S_IFLNK
	case gonfs.FileTypeFIFO:
		return syscall.S_IFIFO
	case gonfs.FileTypeSocket:
		return syscall.S_IFSOCK
	case gonfs.FileTypeCharacter:
		return syscall.S_IFCHR
	case gonfs.FileTypeBlock:
		return syscall.S_IFBLK
	}
	return syscall.S_IFREG
}

func (m *Mount) entry(a *gonfs.Attr, out *fuse.EntryOut) {
	out.NodeId = m.node(a.Ino)
	out.SetEntryTimeout(kernelKeeps)
	out.SetAttrTimeout(kernelKeeps)
	m.attr(a, &out.Attr)
}

// found is entry for a name that was looked up, which the kernel may keep.
func (m *Mount) found(dir uint64, name string, a *gonfs.Attr, out *fuse.EntryOut) {
	m.entry(a, out)
	at, names, attrs := m.keeps(a.Ino)
	mayKeep(dir, name, client.Kept{At: at, Name: names, Attrs: attrs}, out)
}

func mayKeep(dir uint64, name string, k client.Kept, out *fuse.EntryOut) {
	if k.Attrs {
		out.SetAttrTimeout(client.KeepsFor)
	}
	if k.Name && k.At == (client.Known{Ino: dir, Name: name}) {
		out.SetEntryTimeout(client.KeepsFor)
	}
}

// shown is what a listing tells of a file: nil if it isn't known as it is now.
type shown struct {
	a    *gonfs.Attr
	kept client.Kept
}

// known tells of files in a folder what is in memory. The attributes are from
// before it is asked whether they can be kept, as for a single file.
func (m *Mount) known(dir uint64, l []gonfs.DirEntry) []shown {
	r, inos := make([]shown, len(l)), make([]uint64, len(l))
	for n := range l {
		inos[n] = l[n].Attr.Ino
	}
	for n, i := range m.c.RememberedAll(inos) {
		if i != nil && i.Parent == dir && i.Name == l[n].Name {
			r[n].a = m.data.attr(i, true)
		}
	}
	saved := make([]bool, len(l))
	for n := range l {
		saved[n] = r[n].a != nil && m.data.allSaved(inos[n])
	}
	for n, k := range m.c.KeepsAll(inos) {
		if saved[n] {
			r[n].kept = k
		}
	}
	return r
}

// keeps is client.Keeps, and no for what isn't all saved.
func (m *Mount) keeps(ino uint64) (at client.Known, name, attrs bool) {
	if !m.data.allSaved(ino) {
		return
	}
	return m.c.Keeps(ino)
}

// ---- errors

func errno(err error) fuse.Status {
	if err == nil {
		return fuse.OK
	}
	switch s := codeOf(err); s {
	case gonfs.NFSStatusPerm, gonfs.NFSStatusNoEnt, gonfs.NFSStatusAccess, gonfs.NFSStatusExist, gonfs.NFSStatusXDev,
		gonfs.NFSStatusNotDir, gonfs.NFSStatusIsDir, gonfs.NFSStatusInval, gonfs.NFSStatusFBig, gonfs.NFSStatusNoSPC, gonfs.NFSStatusROFS, gonfs.NFSStatusMlink:
		return fuse.Status(s) // the same numbers
	case gonfs.NFSStatusNameTooLong:
		return fuse.Status(syscall.ENAMETOOLONG)
	case gonfs.NFSStatusNotEmpty:
		return fuse.Status(syscall.ENOTEMPTY)
	case gonfs.NFSStatusStale:
		return fuse.Status(syscall.ESTALE)
	case gonfs.NFSStatusDQuot:
		return fuse.Status(syscall.EDQUOT)
	}
	return fuse.EIO
}

// do repeats what the cluster can't answer now, as an NFS client does, until
// whoever asked is killed.
func (m *Mount) do(cancel <-chan struct{}, fn func() error) fuse.Status {
	for {
		err := fn()
		if err == nil || codeOf(err) != gonfs.NFSStatusJukebox {
			return errno(err)
		}
		select {
		case <-cancel:
			return fuse.EINTR
		case <-m.ctx.Done():
			return fuse.EIO
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func longName(name string) bool { return len(name) > 255 }

const tooLong = fuse.Status(syscall.ENAMETOOLONG)

// ---- names

func (m *Mount) Lookup(cancel <-chan struct{}, h *fuse.InHeader, name string, out *fuse.EntryOut) fuse.Status {
	defer tLookup.Since(time.Now())
	if longName(name) {
		return tooLong
	}
	var a *gonfs.Attr
	st := m.do(cancel, func() (err error) { a, err = m.b.lookup(m.ctx, m.ino(h.NodeId), name); return })
	switch {
	case st == fuse.OK:
		m.found(m.ino(h.NodeId), name, a, out)
	case st == fuse.ENOENT: // that there is none can be kept as well
		out.SetEntryTimeout(kernelKeeps)
		return fuse.OK
	}
	return st
}

func (m *Mount) make(cancel <-chan struct{}, h *fuse.InHeader, r *meta.Make, out *fuse.EntryOut) fuse.Status {
	if longName(r.Name) {
		return tooLong
	}
	r.Parent, r.UID, r.GID = m.ino(h.NodeId), h.Uid, h.Gid
	if r.Parent == rootIno {
		return fuse.EACCES
	}
	var a *gonfs.Made
	st := m.do(cancel, func() (err error) { a, err = m.b.make(m.ctx, r); return status(err, true) })
	if st == fuse.OK {
		m.entry(a.Attr, out)
	}
	return st
}

func (m *Mount) Mkdir(cancel <-chan struct{}, in *fuse.MkdirIn, name string, out *fuse.EntryOut) fuse.Status {
	defer tMkdir.Since(time.Now())
	if d := m.ino(in.NodeId); d != rootIno && !m.data.full() && m.c.SettleGone(m.ctx, d, name) == nil {
		if i := m.c.DraftDir(&meta.Make{Parent: d, Name: name, Kind: meta.Dir, Mode: in.Mode & 07777, UID: in.Uid, GID: in.Gid}); i != nil {
			m.entry(m.data.attr(i, true), out)
			return fuse.OK
		}
	}
	return m.make(cancel, &in.InHeader, &meta.Make{Name: name, Kind: meta.Dir, Mode: in.Mode & 07777}, out)
}

func (m *Mount) Symlink(cancel <-chan struct{}, h *fuse.InHeader, target, name string, out *fuse.EntryOut) fuse.Status {
	defer tSymlink.Since(time.Now())
	if len(target) > 4096 {
		return tooLong
	}
	return m.make(cancel, h, &meta.Make{Name: name, Kind: meta.Symlink, Target: target}, out)
}

func (m *Mount) Mknod(cancel <-chan struct{}, in *fuse.MknodIn, name string, out *fuse.EntryOut) fuse.Status {
	r := &meta.Make{Name: name, Kind: meta.File, Mode: in.Mode & 07777}
	switch in.Mode & syscall.S_IFMT {
	case 0, syscall.S_IFREG:
	case syscall.S_IFIFO:
		r.Kind = meta.Fifo
	case syscall.S_IFSOCK:
		r.Kind = meta.Socket
	case syscall.S_IFCHR:
		r.Kind = meta.CharDev
	case syscall.S_IFBLK:
		r.Kind = meta.BlockDev
	default:
		return fuse.EINVAL
	}
	if r.Kind.Device() { // the kernel lets only root come here
		major, minor := in.Rdev>>8&0xfff, in.Rdev&0xff|in.Rdev>>12&0xfff00
		r.Rdev = uint64(major)<<32 | uint64(minor)
	}
	return m.make(cancel, &in.InHeader, r, out)
}

func (m *Mount) Link(cancel <-chan struct{}, in *fuse.LinkIn, name string, out *fuse.EntryOut) fuse.Status {
	defer tLink.Since(time.Now())
	if longName(name) {
		return tooLong
	}
	ino, dir := m.ino(in.Oldnodeid), m.ino(in.NodeId)
	if dir == rootIno {
		return fuse.EACCES
	}
	return m.do(cancel, func() error {
		// What was set of it, and isn't saved, could come undone after a crash
		// under one name and not the other: it is saved first, as is a draft.
		i, err := m.data.change(m.ctx, ino, func() (*meta.Inode, error) { return m.b.link(m.ctx, ino, dir, name) })
		if err != nil {
			return err
		}
		m.entry(m.data.attr(i, true), out)
		return nil
	})
}

func (m *Mount) Readlink(cancel <-chan struct{}, h *fuse.InHeader) (out []byte, st fuse.Status) {
	defer tReadlink.Since(time.Now())
	st = m.do(cancel, func() error {
		a, err := m.b.GetAttr(m.ctx, m.ino(h.NodeId))
		if err == nil {
			out = []byte(a.Target)
		}
		return err
	})
	return out, st
}

func (m *Mount) remove(cancel <-chan struct{}, h *fuse.InHeader, name string, kind gonfs.RemoveKind) fuse.Status {
	return m.do(cancel, func() error { return m.b.Remove(m.ctx, local, m.ino(h.NodeId), name, kind) })
}

func (m *Mount) Unlink(cancel <-chan struct{}, h *fuse.InHeader, name string) fuse.Status {
	defer tUnlink.Since(time.Now())
	i, err := m.c.Lookup(m.ctx, m.ino(h.NodeId), name)
	if err == nil && m.c.IsDraft(i.Ino) && m.data.removeDraft(m.ctx, i.Ino) {
		return fuse.OK
	}
	synced := err == nil && m.data.synced(i.Ino)
	if d := m.ino(h.NodeId); d != rootIno && m.c.RemoveSoon(m.ctx, d, name, false) {
		if !synced {
			return fuse.OK
		}
		// A database may say that something is saved by removing its journal, which
		// mustn't come back.
		return m.do(cancel, func() error { return status(m.c.SettleGone(m.ctx, d, name), true) })
	}
	return m.remove(cancel, h, name, gonfs.RemoveFile)
}

func (m *Mount) Rmdir(cancel <-chan struct{}, h *fuse.InHeader, name string) fuse.Status {
	defer tRmdir.Since(time.Now())
	if d := m.ino(h.NodeId); d != rootIno && m.c.RemoveSoon(m.ctx, d, name, true) {
		return fuse.OK
	}
	return m.remove(cancel, h, name, gonfs.RemoveDir)
}

func (m *Mount) Rename(cancel <-chan struct{}, in *fuse.RenameIn, from, to string) fuse.Status {
	defer tRename.Since(time.Now())
	if in.Flags != 0 {
		return fuse.EINVAL // tools then do without
	}
	if longName(to) {
		return tooLong
	}
	a, b := m.ino(in.NodeId), m.ino(in.Newdir)
	if a == rootIno || b == rootIno {
		return fuse.EACCES
	}
	return m.do(cancel, func() error {
		i, err := m.c.Lookup(m.ctx, a, from)
		if err != nil {
			return status(err, true)
		}
		if err := m.c.SettleGone(m.ctx, b, to); err != nil {
			return status(err, true)
		}
		if m.data.renameDraft(m.ctx, i.Ino, b, to) {
			return nil
		}
		_, err = m.data.rename(m.ctx, &meta.Rename{FromParent: a, FromName: from, ToParent: b, ToName: to}, i.Ino)
		return err
	})
}

// ---- attributes

func (m *Mount) GetAttr(cancel <-chan struct{}, in *fuse.GetAttrIn, out *fuse.AttrOut) fuse.Status {
	defer tGetAttr.Since(time.Now())
	if m.starting.Load() && in.NodeId == fuse.FUSE_ROOT_ID {
		out.Attr = fuse.Attr{Ino: in.NodeId, Mode: syscall.S_IFDIR | 0755, Nlink: 2} // not to be kept
		return fuse.OK
	}
	return m.do(cancel, func() error {
		if err := m.data.sure(m.ino(in.NodeId)); err != nil {
			return err
		}
		a, err := m.b.GetAttr(m.ctx, m.ino(in.NodeId))
		if err == nil {
			out.SetTimeout(kernelKeeps)
			if _, _, ok := m.keeps(a.Ino); ok {
				out.SetTimeout(client.KeepsFor)
			}
			m.attr(a, &out.Attr)
		}
		return err
	})
}

func (m *Mount) SetAttr(cancel <-chan struct{}, in *fuse.SetAttrIn, out *fuse.AttrOut) fuse.Status {
	defer tSetAttr.Since(time.Now())
	ino := m.ino(in.NodeId)
	if ino == rootIno {
		return fuse.EPERM
	}
	var set meta.Attrs
	if v, ok := in.GetMode(); ok {
		set.Mode = &v
	}
	if v, ok := in.GetUID(); ok {
		set.UID = &v
	}
	if v, ok := in.GetGID(); ok {
		set.GID = &v
	}
	if v, ok := in.GetMTime(); ok {
		t := v.UnixNano()
		set.Mtime = &t
	}
	if v, ok := in.GetATime(); ok {
		t := v.UnixNano()
		set.Atime = &t
	}
	return m.do(cancel, func() error {
		i, err := m.b.inode(m.ctx, ino)
		if err != nil {
			return err
		}
		if size, ok := in.GetSize(); ok {
			if i, err = m.b.truncate(m.ctx, m.data.attr(i, true), size, set.Mtime); err != nil {
				return err
			}
		}
		if i.Kind == meta.Dir {
			if x := m.c.SetSoon(ino, &set); x != nil {
				out.SetTimeout(kernelKeeps)
				m.attr(m.data.attr(x, true), &out.Attr)
				return nil
			}
		}
		if (set.Mode != nil || set.UID != nil || set.GID != nil || set.Mtime != nil || set.Atime != nil) && !m.data.setSoon(i, &set) {
			i, err = m.data.change(m.ctx, ino, func() (*meta.Inode, error) {
				i, err := m.c.Inode(m.ctx, ino)
				if err != nil || sameAttrs(i, &set) {
					return i, err
				}
				return m.c.SetAttr(m.ctx, &meta.SetAttr{Ino: ino, Attrs: set})
			})
			if err != nil {
				return err
			}
		}
		out.SetTimeout(kernelKeeps)
		m.attr(m.data.attr(i, true), &out.Attr)
		return nil
	})
}

func (m *Mount) StatFs(cancel <-chan struct{}, in *fuse.InHeader, out *fuse.StatfsOut) fuse.Status {
	return m.do(cancel, func() error {
		s, err := m.b.FSStat(m.ctx, m.ino(in.NodeId))
		if err != nil {
			return err
		}
		const block = 4096
		*out = fuse.StatfsOut{Blocks: s.TotalSize / block, Bfree: s.FreeSize / block, Bavail: s.AvailableSize / block,
			Files: s.TotalFiles, Ffree: s.FreeFiles, Bsize: block, Frsize: block, NameLen: 255}
		return nil
	})
}

// ---- files

func (m *Mount) open(ino uint64, out *fuse.OpenOut) {
	h := &handle{ino: ino, f: m.data.use(ino)}
	m.data.lock()
	h.f.opens++
	m.data.mu.Unlock()
	out.Fh = m.next.Add(1)
	m.handles.Store(out.Fh, h)
}

func (m *Mount) handle(fh uint64) *handle {
	if h, ok := m.handles.Load(fh); ok {
		return h.(*handle)
	}
	return nil
}

// fresh says whether the kernel's pages of a file are of its content as it is
// now, and that from now on they are.
func (m *Mount) fresh(i *meta.Inode) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pages) > 1_000_000 {
		clear(m.pages)
	}
	ok := m.pages[i.Ino] == i.Data
	m.pages[i.Ino] = i.Data
	return ok
}

func (m *Mount) Open(cancel <-chan struct{}, in *fuse.OpenIn, out *fuse.OpenOut) fuse.Status {
	defer tOpen.Since(time.Now())
	return m.do(cancel, func() error {
		if err := m.data.sure(m.ino(in.NodeId)); err != nil {
			return err
		}
		i, err := m.b.inode(m.ctx, m.ino(in.NodeId))
		if err != nil {
			return err
		}
		if in.Flags&syscall.O_ACCMODE != syscall.O_RDONLY && i.Snap != 0 {
			return fail(gonfs.NFSStatusROFS, nil)
		}
		if in.Flags&syscall.O_ACCMODE != syscall.O_RDONLY && i.Held(time.Now().UnixNano()) {
			return errPerm
		}
		if in.Flags&syscall.O_ACCMODE != syscall.O_RDONLY && m.c.ReadOnly(i.Bucket) {
			return errAccess
		}
		if m.fresh(i) {
			out.OpenFlags |= fuse.FOPEN_KEEP_CACHE
		}
		m.open(i.Ino, out)
		return nil
	})
}

func (m *Mount) Create(cancel <-chan struct{}, in *fuse.CreateIn, name string, out *fuse.CreateOut) fuse.Status {
	defer tCreate.Since(time.Now())
	m.data.keepUp(cancel)
	if d := m.ino(in.NodeId); d != rootIno && !m.data.full() && m.c.SettleGone(m.ctx, d, name) == nil {
		r := &meta.Make{Parent: d, Name: name, Kind: meta.File, Mode: in.Mode & 07777, UID: in.Uid, GID: in.Gid}
		i := m.c.Draft(r)
		if i == nil && m.c.HoldNow(m.ctx, d) {
			i = m.c.Draft(r)
		}
		if i != nil {
			f := m.data.draft(i.Ino)
			m.entry(m.data.attr(i, true), &out.EntryOut)
			m.open(i.Ino, &out.OpenOut)
			m.handle(out.Fh).made = d
			m.data.unuse(f)
			return fuse.OK
		}
	}
	for {
		st := m.make(cancel, &in.InHeader, &meta.Make{Name: name, Kind: meta.File, Mode: in.Mode & 07777}, &out.EntryOut)
		if st == fuse.OK {
			m.open(m.ino(out.NodeId), &out.OpenOut)
			h := m.handle(out.Fh)
			f := h.f
			h.made = m.ino(in.NodeId)
			if i := m.c.Remembered(f.ino); i != nil {
				m.fresh(i)
			}
			m.data.lock()
			f.made = time.Now()
			m.data.mu.Unlock()
			return st
		}
		if st != fuse.Status(syscall.EEXIST) || in.Flags&syscall.O_EXCL != 0 {
			return st
		}
		// Another made it just now: open that.
		st = m.do(cancel, func() error {
			a, err := m.b.lookup(m.ctx, m.ino(in.NodeId), name)
			if err != nil {
				return err
			}
			if a.Type != gonfs.FileTypeRegular {
				return fail(gonfs.NFSStatusExist, nil)
			}
			if in.Flags&syscall.O_TRUNC != 0 {
				i, err := m.b.truncate(m.ctx, a, 0, nil)
				if err != nil {
					return err
				}
				a = m.data.attr(i, true)
			}
			m.entry(a, &out.EntryOut)
			m.open(a.Ino, &out.OpenOut)
			return nil
		})
		if st != fuse.ENOENT {
			return st
		}
	}
}

func (m *Mount) Read(cancel <-chan struct{}, in *fuse.ReadIn, buf []byte) (fuse.ReadResult, fuse.Status) {
	defer tRead.Since(time.Now())
	var n int
	st := m.do(cancel, func() (err error) {
		n, _, err = m.b.read(m.ctx, local, m.ino(in.NodeId), buf[:min(len(buf), int(in.Size))], in.Offset)
		return
	})
	return fuse.ReadResultData(buf[:n]), st
}

func (m *Mount) Write(cancel <-chan struct{}, in *fuse.WriteIn, data []byte) (uint32, fuse.Status) {
	defer tWrite.Since(time.Now())
	h := m.handle(in.Fh)
	r := &gonfs.WriteRequest{Cred: local, Ino: m.ino(in.NodeId), Off: in.Offset, Data: append([]byte(nil), data...)}
	st := m.do(cancel, func() error {
		// If locks are lost after this, the write is refused and comes back here.
		r.Epoch = m.b.Epoch()
		if h != nil && h.isBroken() {
			return fail(gonfs.NFSStatusIO, nil)
		}
		ctx := m.ctx
		if in.WriteFlags&fuse.WRITE_CACHE != 0 {
			ctx = context.WithValue(ctx, mappedKey{}, true)
		}
		_, _, err := m.b.data.write(ctx, r)
		return err
	})
	if st != fuse.OK {
		return 0, st
	}
	return uint32(len(data)), st
}

// Settle is to be called to save a draft: see client.Config.
func (m *Mount) Settle(ctx context.Context, ino uint64) error {
	return m.data.saveDraft(ctx, ino)
}

// save saves a file and says if anything written to it was lost before.
func (m *Mount) save(cancel <-chan struct{}, f *file) fuse.Status {
	st := m.do(cancel, func() error { return m.data.save(m.ctx, f) })
	m.data.lock()
	defer m.data.mu.Unlock()
	if f.lost {
		f.lost = false
		return fuse.EIO
	}
	return st
}

// Flush is called for every close.
func (m *Mount) Flush(cancel <-chan struct{}, in *fuse.FlushIn) fuse.Status {
	defer tFlush.Since(time.Now())
	h := m.handle(in.Fh)
	if h == nil {
		return fuse.OK
	}
	m.data.lock()
	// A draft is saved soon, unless some of it is being saved already: the rest
	// would come after it is one.
	// With little room that may not work, and this is the last time to say so.
	todo := h.f.dirty() && (!h.f.draft || len(h.f.busy) > 0 || m.data.c.Tight()) || h.f.lost
	has := h.f.jn.j != nil
	m.data.mu.Unlock()
	st := fuse.OK
	if todo && !(has && m.data.journal(m.ctx, h.f)) {
		st = m.save(cancel, h.f)
	}
	m.unlock(h, owner(in.LockOwner, false))
	return st
}

func (m *Mount) Fsync(cancel <-chan struct{}, in *fuse.FsyncIn) fuse.Status {
	defer tFsync.Since(time.Now())
	h := m.handle(in.Fh)
	if h == nil {
		return fuse.OK
	}
	m.data.lock()
	h.f.synced = true
	m.data.mu.Unlock()
	const onlyData = 1 // as for fdatasync
	if in.FsyncFlags&onlyData != 0 {
		m.data.lock()
		none := !h.f.dirty() && !h.f.draft && !h.f.lost
		m.data.mu.Unlock()
		if none {
			return fuse.OK // times, a mode or an owner may wait, which it isn't about
		}
	}
	if m.data.journal(m.ctx, h.f) {
		return fuse.OK
	}
	return m.save(cancel, h.f)
}

// Fallocate makes holes, which is what discard in a virtual machine comes to, and
// zeros. It sets no room aside, so programs that want that are told it can't be
// done, and write zeros themselves.
func (m *Mount) Fallocate(cancel <-chan struct{}, in *fuse.FallocateIn) fuse.Status {
	defer tFallocate.Since(time.Now())
	switch in.Mode &^ unix.FALLOC_FL_KEEP_SIZE {
	case unix.FALLOC_FL_PUNCH_HOLE, unix.FALLOC_FL_ZERO_RANGE:
	default:
		return fuse.Status(syscall.EOPNOTSUPP) // with ENOSYS the kernel wouldn't ask again for any
	}
	h := m.handle(in.Fh)
	return m.do(cancel, func() error {
		epoch := m.b.Epoch() // as for Write
		if h != nil && h.isBroken() {
			return fail(gonfs.NFSStatusIO, nil)
		}
		ino := m.ino(in.NodeId)
		i, err := m.b.inode(m.ctx, ino)
		if err != nil {
			return err
		}
		a, end := m.data.attr(i, true), in.Offset+in.Length
		if err := m.data.punch(m.ctx, ino, in.Offset, min(end, a.Size), a.Size, epoch); err != nil {
			return err
		}
		if in.Mode&unix.FALLOC_FL_KEEP_SIZE == 0 && end > a.Size {
			_, err = m.b.truncate(m.ctx, a, end, nil)
		}
		return err
	})
}

func (m *Mount) Release(_ <-chan struct{}, in *fuse.ReleaseIn) {
	defer tRelease.Since(time.Now())
	x, ok := m.handles.LoadAndDelete(in.Fh)
	if !ok {
		return
	}
	h := x.(*handle)
	m.stop(h)
	h.mu.Lock()
	l := h.owner
	h.owner = nil
	h.mu.Unlock()
	for o := range l {
		m.drop(h.ino, o)
	}
	m.data.lock()
	h.f.opens--
	m.data.mu.Unlock()
	m.data.closing(h.f)
	m.data.unuse(h.f)
}

// ---- locks

func owner(o uint64, flock bool) string {
	s := strconv.FormatUint(o, 16)
	if flock {
		s += "f"
	}
	return s
}

// unlock drops an owner's locks on a file, if it took any by this handle.
func (m *Mount) unlock(h *handle, o string) {
	h.mu.Lock()
	has := h.owner[o]
	delete(h.owner, o)
	h.mu.Unlock()
	if has {
		m.drop(h.ino, o)
	}
}

func (m *Mount) drop(ino uint64, o string) {
	try := func() bool {
		err := m.locks.Unlock(gonfs.LockOwner{Client: m.id, Owner: o}, name(ino), gonfs.LockRange{End: math.MaxUint64})
		return err == nil || codeOf(err) != gonfs.NFSStatusJukebox
	}
	if !try() {
		go func() { // the kernel gives the owner's number to another only much later
			for m.ctx.Err() == nil && !try() {
				time.Sleep(time.Second)
			}
		}()
	}
}

func lockRange(k *fuse.FileLock) gonfs.LockRange {
	r := gonfs.LockRange{Start: k.Start, End: math.MaxUint64, Exclusive: k.Typ == syscall.F_WRLCK}
	if k.End < math.MaxInt64 {
		r.End = k.End + 1
	}
	return r
}

func (m *Mount) GetLk(cancel <-chan struct{}, in *fuse.LkIn, out *fuse.LkOut) fuse.Status {
	return m.do(cancel, func() error {
		c, err := m.locks.Test(gonfs.LockOwner{Client: m.id, Owner: owner(in.Owner, in.LkFlags&fuse.LK_FLOCK != 0)}, name(m.ino(in.NodeId)), lockRange(&in.Lk))
		if err != nil {
			return err
		}
		out.Lk = fuse.FileLock{Typ: syscall.F_UNLCK}
		if c != nil {
			out.Lk = fuse.FileLock{Start: c.Start, End: math.MaxInt64, Typ: syscall.F_RDLCK}
			if c.End <= math.MaxInt64 {
				out.Lk.End = c.End - 1
			}
			if c.Exclusive {
				out.Lk.Typ = syscall.F_WRLCK
			}
		}
		return nil
	})
}

func (m *Mount) SetLk(cancel <-chan struct{}, in *fuse.LkIn) fuse.Status {
	defer tSetLk.Since(time.Now())
	return m.lock(cancel, in, false)
}
func (m *Mount) SetLkw(cancel <-chan struct{}, in *fuse.LkIn) fuse.Status {
	defer tSetLkw.Since(time.Now())
	return m.lock(cancel, in, true)
}

func (m *Mount) lock(cancel <-chan struct{}, in *fuse.LkIn, wait bool) fuse.Status {
	h := m.handle(in.Fh)
	if h == nil {
		return fuse.EBADF
	}
	id := owner(in.Owner, in.LkFlags&fuse.LK_FLOCK != 0)
	o, r := gonfs.LockOwner{Client: m.id, Owner: id}, lockRange(&in.Lk)
	if in.Lk.Typ == syscall.F_UNLCK {
		h.mu.Lock()
		h.broken = false
		h.mu.Unlock()
		return m.do(cancel, func() error { return m.locks.Unlock(o, name(h.ino), r) })
	}
	h.mu.Lock()
	if h.owner == nil {
		h.owner = map[string]bool{}
	}
	h.owner[id] = true
	h.mu.Unlock()
	for pause := 2 * time.Millisecond; ; pause = min(pause*2, 100*time.Millisecond) {
		var c *gonfs.LockConflict
		var here bool
		st := m.do(cancel, func() (err error) { here, c, err = m.locks.lock(o, name(h.ino), r); return })
		if st != fuse.OK {
			return st
		}
		if c == nil {
			if st := m.do(cancel, func() error { return m.data.sure(h.ino) }); st != fuse.OK {
				return st
			}
			m.reread(h.ino, here) // what is read under the lock is to be what the last one wrote
			return fuse.OK
		}
		if !wait {
			return fuse.EAGAIN
		}
		select {
		case <-cancel:
			return fuse.EINTR
		case <-m.ctx.Done():
			return fuse.EIO
		case <-time.After(pause):
		}
	}
}

// SessionLost is as for Server: programs that wrote under a lock get EIO.
func (m *Mount) SessionLost() {
	m.log.Warn("the session was lost, and all locks with it")
	was := m.locks.reset()
	m.handles.Range(func(_, x any) bool {
		h := x.(*handle)
		h.mu.Lock()
		if len(h.owner) > 0 && was(h.ino) {
			h.owner, h.broken = nil, true
		}
		h.mu.Unlock()
		return true
	})
	m.data.lost(was)
}

// ---- folders

func (m *Mount) OpenDir(cancel <-chan struct{}, in *fuse.OpenIn, out *fuse.OpenOut) fuse.Status {
	defer tOpenDir.Since(time.Now())
	out.Fh = m.next.Add(1)
	ino := m.ino(in.NodeId)
	m.handles.Store(out.Fh, &handle{ino: ino})
	// The kernel may keep the list, and use the one it has if the folder is as it
	// was when that was begun. Files' attributes come with a new one, so it gets
	// one before those are too old.
	if _, _, attrs := m.keeps(ino); !attrs {
		return fuse.OK
	}
	i := m.c.Remembered(ino)
	if i == nil {
		return fuse.OK
	}
	out.OpenFlags |= fuse.FOPEN_CACHE_DIR
	m.mu.Lock()
	defer m.mu.Unlock()
	if l := m.lists[ino]; l.version == i.Version && time.Since(l.at) < client.KeepsFor {
		out.OpenFlags |= fuse.FOPEN_KEEP_CACHE
		return fuse.OK
	}
	if len(m.lists) > 1_000_000 {
		clear(m.lists)
	}
	m.lists[ino] = listed{i.Version, time.Now()}
	return fuse.OK
}

func (m *Mount) ReleaseDir(in *fuse.ReleaseIn) {
	if h := m.handle(in.Fh); h != nil {
		m.stop(h)
	}
	m.handles.Delete(in.Fh)
}

// FsyncDir saves the files that were made in a folder and aren't in the cluster.
func (m *Mount) FsyncDir(cancel <-chan struct{}, in *fuse.FsyncIn) fuse.Status {
	return m.do(cancel, func() error {
		if err := m.c.SettleDir(m.ctx, m.ino(in.NodeId)); err != nil {
			return status(err, true)
		}
		return nil
	})
}

func (m *Mount) ReadDir(cancel <-chan struct{}, in *fuse.ReadIn, out *fuse.DirEntryList) fuse.Status {
	defer tReadDir.Since(time.Now())
	return m.readDir(cancel, in, out, false)
}

func (m *Mount) ReadDirPlus(cancel <-chan struct{}, in *fuse.ReadIn, out *fuse.DirEntryList) fuse.Status {
	defer tReadDirPlus.Since(time.Now())
	return m.readDir(cancel, in, out, true)
}

// knownAtOnce is how many files of a listing are looked up together: so many fit in
// an answer to most programs.
const knownAtOnce = 64

func (m *Mount) readDir(cancel <-chan struct{}, in *fuse.ReadIn, out *fuse.DirEntryList, plus bool) fuse.Status {
	h := m.handle(in.Fh)
	if h == nil {
		return fuse.EBADF
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	add := func(e fuse.DirEntry, i shown) bool {
		if !plus {
			return out.AddDirEntry(e)
		}
		x := out.AddDirLookupEntry(e)
		if x == nil {
			return false
		}
		if i.a != nil {
			m.entry(i.a, x)
			mayKeep(h.ino, e.Name, i.kept, x)
		}
		return true
	}
	at := in.Offset
	for at < 2 { // cookies are over 2
		if !add(fuse.DirEntry{Name: []string{".", ".."}[at], Ino: in.NodeId, Mode: syscall.S_IFDIR, Off: at + 1}, shown{}) {
			return fuse.OK
		}
		at++
	}
	if at == 2 {
		at = 0
	}
	// The kernel asks for a few at a time: go on in what was listed before.
	n := -1
	if h.list != nil && at == h.from && at != 0 {
		n = 0
	} else if at != 0 {
		for k := range h.list {
			if h.list[k].Cookie == at {
				n = k + 1
				break
			}
		}
	}
	if n < 0 || n == len(h.list) && !h.eof {
		if st := m.do(cancel, func() (err error) {
			h.list, h.eof, err = m.b.ReadDir(m.ctx, local, h.ino, at, dirPage)
			h.from = at
			return
		}); st != fuse.OK {
			h.list = nil
			return st
		}
		n = 0
	}
	var now []shown // of some from here on
	for ; n < len(h.list); n++ {
		e := &h.list[n]
		// The list may be from a while ago. Attributes are given with it only
		// if they are known as they are now.
		var i shown
		if plus && h.ino != rootIno {
			if len(now) == 0 {
				now = m.known(h.ino, h.list[n:min(n+knownAtOnce, len(h.list))])
			}
			i, now = now[0], now[1:]
		}
		if !add(fuse.DirEntry{Name: e.Name, Ino: m.node(e.Attr.Ino), Mode: typeBits(e.Attr.Type), Off: e.Cookie}, i) {
			break
		}
	}
	return fuse.OK
}
