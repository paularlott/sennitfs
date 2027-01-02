package nfs

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// store holds what clients wrote and the cluster doesn't have yet.
//
// Clients keep their copy until a COMMIT succeeds with the write verifier the
// writes were answered with. So whatever is dropped here without having been
// saved changes the verifier, and they send it again.
type store struct {
	ctx    context.Context
	c      *client.Client
	log    *slog.Logger
	max    int64
	locked func(ino uint64) bool
	// saved, when set, is told of a file's content as it was before and after
	// what was written here went in.
	saved func(before, after *meta.Inode)
	kick  chan struct{}
	slots chan struct{} // for saving in the background

	draftKick chan struct{}

	mu     sync.Mutex
	files  map[uint64]*file
	total  int64
	room   chan struct{} // closed when there is more
	verf   [8]byte
	epoch  uint64  // goes up when data is dropped
	todo   []*file // to save in the background, by this many at once
	savers int

	quotas quotas // see quota.go

	drafts   int
	noDrafts bool    // no new ones, as this ends
	closed   []*file // drafts, in the order they were closed

	journals bool           // see journal.go
	ending   sync.WaitGroup // journals that are given up
	news     atomic.Bool    // there is something in the next ones
	sealMu   sync.Mutex     // for them, held only shortly
	seals    map[uint64]uint64
	doubts   uint64
	doubted  uint64
}

const (
	saveAfter = 2 * time.Second
	saveSize  = 32 << 20 // of one file, saved without waiting
	remember  = 5 * time.Second

	attrsAfter = 200 * time.Millisecond // of a file made just now
)

type file struct {
	ino  uint64
	busy chan struct{} // held to save the file, cut it, or set its times

	// The rest is under store.mu.
	users  int
	spans  []client.Span // in the order they came: later ones win
	bytes  int64
	saving []client.Span // before spans
	saveN  int64
	cancel context.CancelFunc // of saving
	punch  context.CancelFunc // of making holes: see holes.go
	void   bool               // what is being saved was dropped
	queued bool
	since  time.Time // the oldest of spans came
	retry  time.Time // not saved in the background before
	mtime  time.Time // of the last write
	writes uint64    // goes up with each
	locked bool      // when some of it was written
	// last is the file as the last change made here left it. It counts only
	// where it is newer than what the cluster was asked for before.
	last    *meta.Inode
	seen    time.Time   // the file was known to exist
	known   *meta.Inode // as it was then
	setID   bool        // somebody who isn't root wrote some of it
	touched time.Time

	// Only for files used through a mount here: see mount_linux.go.
	made        time.Time
	draft       bool // the cluster doesn't have it: see client.Draft
	opens       int
	attrs       *meta.Attrs // set, and not saved yet
	savingAttrs *meta.Attrs // being saved, older than attrs
	attrsAt     time.Time   // when they were set
	lost        bool        // data was dropped: to be told
	synced      bool        // a program asked for that
	jn          journaled   // see journal.go

	near near // see near.go
}

func newStore(ctx context.Context, c *client.Client, log *slog.Logger, max int64, locked func(uint64) bool) *store {
	s := &store{ctx: ctx, c: c, log: log, max: max, locked: locked, kick: make(chan struct{}, 1),
		slots: make(chan struct{}, 8), files: map[uint64]*file{}, room: make(chan struct{}), draftKick: make(chan struct{}, 1)}
	rand.Read(s.verf[:])
	return s
}

func (s *store) use(ino uint64) *file {
	s.lock()
	defer s.mu.Unlock()
	f := s.files[ino]
	if f == nil {
		// The start of writes is another after data was dropped, so the
		// change attribute doesn't come back to a value it had.
		f = &file{ino: ino, busy: make(chan struct{}, 1), jn: journaled{adding: make(chan struct{}, 1)}, writes: s.epoch % 1024 << 10}
		s.files[ino] = f
	}
	f.users++
	f.touched = time.Now()
	return f
}

func (s *store) unuse(f *file) {
	s.lock()
	f.users--
	s.mu.Unlock()
}

// synced says whether a program synced the file, a short while ago or while it
// has it open.
func (s *store) synced(ino uint64) bool {
	s.lock()
	defer s.mu.Unlock()
	f := s.files[ino]
	return f != nil && f.synced
}

func (f *file) dirty() bool { return len(f.spans)+len(f.saving) > 0 }

// waiting is dirty, or has attributes to save.
func (f *file) waiting() bool { return f.dirty() || f.draft || f.attrs != nil || f.savingAttrs != nil }

// over is what a set and then b on top of it come to. Neither is changed.
func over(a, b *meta.Attrs) *meta.Attrs {
	if a == nil || b == nil {
		return cmp.Or(a, b)
	}
	x := *a
	x.Mode, x.UID, x.GID, x.Mtime = cmp.Or(b.Mode, a.Mode), cmp.Or(b.UID, a.UID), cmp.Or(b.GID, a.GID), cmp.Or(b.Mtime, a.Mtime)
	x.Atime = cmp.Or(b.Atime, a.Atime)
	return &x
}

func (s *store) currentEpoch() uint64 {
	s.lock()
	defer s.mu.Unlock()
	return s.epoch
}

func (s *store) verifier() [8]byte {
	s.lock()
	defer s.mu.Unlock()
	return s.verf
}

// freed takes n bytes off the total. s.mu is held.
func (s *store) freed(n int64) {
	if s.total -= n; n > 0 {
		close(s.room)
		s.room = make(chan struct{})
	}
}

// dropped is to be called when data was. s.mu is held.
func (s *store) dropped() {
	s.epoch++
	rand.Read(s.verf[:])
}

func (s *store) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// mappedKey is in the context of a write that the kernel makes for memory a file
// is mapped to. No program can be told that it was refused, and the kernel would
// forget the data: a database that has its index there would read old parts of it.
// So it is taken, and saved when there is room.
type mappedKey struct{}

var errAgain = errors.New("data was dropped before it was saved")

// write takes data in. The inode returned is nil when the file wasn't looked at.
func (s *store) write(ctx context.Context, r *gonfs.WriteRequest) (*meta.Inode, [8]byte, error) {
	const most = 1 << 52 // see go-nfs, which tells clients
	if r.Off > most || r.Off+uint64(len(r.Data)) > most {
		return nil, [8]byte{}, fail(gonfs.NFSStatusFBig, nil)
	}
	f := s.use(r.Ino)
	defer s.unuse(f)

	// While writes go on the file isn't looked at for each of them, but every
	// 2 s. If it is removed meanwhile, COMMIT says so. If another server took
	// the right to write away, that counts from then on.
	s.lock()
	known := f.known
	if !f.dirty() || time.Since(f.seen) >= saveAfter || known != nil && (!permsOf(known).MayIO(r.Cred, gonfs.MayWrite) || s.c.ReadOnly(known.Bucket)) {
		known = nil
	} else if f.last != nil && f.last.Version > known.Version {
		known = f.last
	}
	s.mu.Unlock()
	var i *meta.Inode
	if known == nil || known.Held(time.Now().UnixNano()) || !r.Cred.Root() && meta.WithoutSetID(known.Mode) != known.Mode || !permsOf(known).MayIO(r.Cred, gonfs.MayWrite) {
		var err error
		if i, err = s.c.Inode(ctx, r.Ino); err != nil {
			return nil, [8]byte{}, status(err, true)
		}
		switch {
		case i.Unlinked != 0 && s.saved == nil: // see backend.mount
			return nil, [8]byte{}, fail(gonfs.NFSStatusStale, nil)
		case i.Kind == meta.Dir:
			return nil, [8]byte{}, fail(gonfs.NFSStatusIsDir, nil)
		case i.Kind != meta.File:
			return nil, [8]byte{}, fail(gonfs.NFSStatusInval, nil)
		case i.Snap != 0:
			return nil, [8]byte{}, fail(gonfs.NFSStatusROFS, nil)
		case i.Held(time.Now().UnixNano()): // the masters would refuse it later
			return nil, [8]byte{}, errPerm
		case !permsOf(i).MayIO(r.Cred, gonfs.MayWrite), s.c.ReadOnly(i.Bucket):
			return nil, [8]byte{}, errAccess
		}
		if !r.Cred.Root() {
			if i, err = s.dropSetID(ctx, i); err != nil {
				return nil, [8]byte{}, status(err, true)
			}
		}
	}
	n := int64(len(r.Data))
	if err := s.quotas.room(ctx, s, f, cmp.Or(i, known), r.Off+uint64(n)); err != nil && n > 0 {
		return nil, [8]byte{}, status(err, true)
	}
	mapped := ctx.Value(mappedKey{}) != nil
	if b := cmp.Or(i, known); n > 0 && b != nil && !mapped {
		// A program that is told that something is written can't be told later that
		// there was no room for it.
		if err := s.c.Room(ctx, b.Bucket); err != nil {
			return nil, [8]byte{}, status(err, true)
		}
	}
	var timeout <-chan time.Time
	for {
		s.lock()
		if r.Epoch != s.epoch {
			s.mu.Unlock()
			return nil, [8]byte{}, fail(gonfs.NFSStatusJukebox, errAgain)
		}
		if n == 0 || s.total == 0 || s.total+n <= s.max || mapped && s.c.Tight() {
			break
		}
		room := s.room
		s.mu.Unlock()
		s.wake()
		if timeout == nil {
			t := time.NewTimer(20 * time.Second)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-room:
		case <-timeout:
			return nil, [8]byte{}, fail(gonfs.NFSStatusJukebox, errors.New("too much data waits to be saved"))
		case <-ctx.Done():
			return nil, [8]byte{}, fail(gonfs.NFSStatusJukebox, ctx.Err())
		}
	}
	// s.mu is held.
	now := time.Now()
	if n > 0 {
		if !f.dirty() {
			f.locked = false
		}
		if len(f.spans) == 0 {
			f.since = now
		}
		if f.allIn() {
			f.jn.loose = now
		}
		f.locked = f.locked || s.locked(f.ino)
		f.append(client.Span{Off: int64(r.Off), Data: r.Data})
		f.bytes += n
		s.total += n
		f.mtime = now
		if f.attrs != nil && f.attrs.Mtime != nil {
			x := *f.attrs
			x.Mtime = nil // this is later
			f.attrs = &x
		}
		f.writes++
		f.setID = f.setID || !r.Cred.Root()
	}
	if i != nil {
		f.seen, f.known = now, i
	}
	verf := s.verf
	wake := f.bytes >= saveSize || s.total > s.max/2
	s.mu.Unlock()
	if r.Stable {
		if err := s.save(ctx, f); err != nil {
			return nil, [8]byte{}, err
		}
		if s.currentEpoch() != r.Epoch { // maybe this was in what was dropped
			return nil, [8]byte{}, fail(gonfs.NFSStatusJukebox, errAgain)
		}
	} else if wake {
		s.wake()
	}
	return i, verf, nil
}

// dropSetID takes setuid and setgid off a file that somebody who isn't root
// writes to. It returns the file as it is then.
func (s *store) dropSetID(ctx context.Context, i *meta.Inode) (*meta.Inode, error) {
	for range 20 {
		m := meta.WithoutSetID(i.Mode)
		if m == i.Mode {
			return i, nil
		}
		n, err := s.c.SetAttr(ctx, &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Mode: &m}, IfVersion: i.Version})
		if err == nil {
			return n, nil
		}
		if meta.CodeOf(err) != meta.Changed {
			return nil, err
		}
		if i, err = s.c.Inode(ctx, i.Ino); err != nil {
			return nil, err
		}
	}
	return nil, fail(gonfs.NFSStatusJukebox, nil)
}

func (s *store) hold(ctx context.Context, f *file) error {
	select {
	case f.busy <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fail(gonfs.NFSStatusJukebox, ctx.Err())
	}
}

// holdSaved is hold for a change that the cluster makes to the file: it has to
// have it, and all that was written before. The client would save a draft first,
// and wait for this one's hold.
func (s *store) holdSaved(ctx context.Context, f *file) error {
	if err := s.hold(ctx, f); err != nil {
		return err
	}
	s.lock()
	todo := f.draft || f.dirty()
	s.mu.Unlock()
	if todo || s.c.IsDraft(f.ino) {
		if err := s.saveHeld(f); err != nil {
			<-f.busy
			return err
		}
	}
	return nil
}

// save gives the cluster all that was written before the call. If it fails the
// data is still here, to be saved another time, unless the file is gone.
func (s *store) save(ctx context.Context, f *file) error {
	if err := s.hold(ctx, f); err != nil {
		return err
	}
	defer func() { <-f.busy }()
	return s.saveHeld(f)
}

// saveHeld is save for one who holds f.busy. A client that goes away doesn't
// stop it.
func (s *store) saveHeld(f *file) error {
	s.lock()
	if len(f.saving) == 0 {
		f.saving = f.spans
	} else { // the last time ended in a panic
		f.saving = append(f.saving, f.spans...)
	}
	f.saveN, f.spans, f.bytes = f.saveN+f.bytes, nil, 0
	f.savingAttrs, f.attrs = over(f.savingAttrs, f.attrs), nil
	attrs := f.savingAttrs
	draft := f.draft
	j, last := f.jn.j, f.jn.over
	if len(f.saving) == 0 && attrs == nil && !draft {
		if last {
			s.closeJournal(f)
		}
		s.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	saved, doubt := uint64(0), f.jn.doubt
	if j != nil {
		saved = j.Last() // all of it is in saving
		ctx = j.By(ctx, saved)
	}
	f.cancel, f.void = cancel, false
	spans, mtime, since, setID := f.saving, f.mtime, f.since, f.setID
	var shown time.Time // see attr
	if len(spans) > 0 {
		shown = mtime
	}
	if attrs != nil && f.attrsAt.After(shown) {
		shown = f.attrsAt
	}
	if !shown.IsZero() {
		ctx = client.Shown(ctx, shown)
	}
	f.setID = false
	s.mu.Unlock()

	var before *meta.Inode
	if s.saved != nil && len(spans) > 0 {
		before = s.c.Remembered(f.ino)
	}
	var i *meta.Inode
	var err error
	if draft {
		i, err = s.c.SaveDraft(ctx, f.ino, spans, mtime.UnixNano(), attrs)
	} else {
		i, err = s.c.WriteAttrs(ctx, f.ino, spans, mtime.UnixNano(), attrs)
	}
	var empty *meta.Inode
	if draft && meta.CodeOf(err) == meta.Full && len(spans) > 0 {
		empty, _ = s.c.EmptyDraft(ctx, f.ino, mtime.UnixNano(), attrs) // the content stays here
	}
	if err == nil && before != nil {
		s.saved(before, i)
	}
	if err == nil && setID { // it may have got setuid since it was written to
		if n, err := s.dropSetID(ctx, i); err == nil {
			i = n
		} else {
			s.log.Error("a file that was written to may still be setuid", "file", f.ino, "error", err)
		}
	}

	s.lock()
	defer s.mu.Unlock()
	f.cancel = nil
	if err != nil {
		f.attrs = over(f.savingAttrs, f.attrs)
	}
	f.savingAttrs = nil
	if empty != nil {
		f.saw(empty)
	}
	if draft && !s.c.IsDraft(f.ino) {
		f.draft = false
		s.drafts--
	}
	if f.void {
		return fail(gonfs.NFSStatusJukebox, errAgain)
	}
	if err == nil {
		if j != nil {
			j.Saved(saved)
			if f.jn.j == j && f.jn.doubt == doubt {
				f.jn.doubt = 0
			}
			if f.jn.j == j && last {
				s.closeJournal(f)
			}
		}
		s.freed(f.saveN)
		f.jn.base += uint64(len(f.saving))
		f.saving, f.saveN, f.retry = nil, 0, time.Time{}
		f.removed()
		f.saw(i)
		return nil
	}
	if j != nil && meta.CodeOf(err) == meta.JournalGone {
		// What was in it is in the file, and maybe others' changes after it. The
		// rest is still to be saved.
		f.spans, f.bytes = append(f.saving, f.spans...), f.saveN+f.bytes
		f.saving, f.saveN = nil, 0
		f.setID, f.since = f.setID || setID, since
		if f.jn.j == j {
			s.taken(f)
		}
		s.mu.Unlock()
		defer s.lock() // for the deferred unlock
		return s.saveHeld(f)
	}
	switch meta.CodeOf(err) {
	case meta.Stale, meta.NoBucket, meta.Invalid, meta.IsDir, meta.TooBig:
		// It will never work.
		s.log.Warn("written data can't be saved and is dropped", "file", f.ino, "bytes", f.saveN+f.bytes, "error", err)
		s.drop(f)
		f.attrs = nil
		s.dropped()
		return status(err, true)
	}
	s.log.Warn("saving a file failed and will be tried again", "file", f.ino, "bytes", f.saveN+f.bytes, "error", err)
	f.spans, f.bytes = append(f.saving, f.spans...), f.saveN+f.bytes
	f.saving, f.saveN = nil, 0
	f.setID = f.setID || setID
	f.since, f.retry = since, time.Now().Add(3*time.Second)
	return status(err, true)
}

// saw notes the file as a change left it. store.mu is held.
func (f *file) saw(i *meta.Inode) {
	if i != nil && (f.last == nil || i.Version > f.last.Version) {
		f.last = i
	}
	f.touched = time.Now()
}

// changed is saw for a change made elsewhere in this server.
func (s *store) changed(i *meta.Inode) {
	s.lock()
	defer s.mu.Unlock()
	if f := s.files[i.Ino]; f != nil {
		f.saw(i)
	}
}

// drop forgets a file's data. s.mu is held.
func (s *store) drop(f *file) {
	n := f.bytes + f.saveN
	f.jn.base += uint64(len(f.saving) + len(f.spans))
	f.lost = f.lost || n > 0
	f.spans, f.bytes, f.saving, f.saveN = nil, 0, nil, 0
	f.removed()
	s.freed(n)
}

// closeJournal gives a file's journal up, once all is saved. s.mu is held.
func (s *store) closeJournal(f *file) {
	j := f.jn.j
	f.jn.j, f.jn.over, f.jn.doubt = nil, false, 0
	s.ending.Go(func() {
		if err := j.Close(s.ctx); err != nil {
			s.log.Debug("giving up a journal", "file", f.ino, "error", err)
		}
	})
}

// commit saves a file, and returns the verifier that goes with it.
func (s *store) commit(ctx context.Context, ino uint64) ([8]byte, error) {
	f := s.use(ino)
	defer s.unuse(f)
	if err := s.save(ctx, f); err != nil {
		return [8]byte{}, err
	}
	// Asked for only now: had the data been dropped before, it is another.
	return s.verifier(), nil
}

func (s *store) flushFile(ino uint64) error {
	s.lock()
	f := s.files[ino]
	dirty := f != nil && f.waiting()
	s.mu.Unlock()
	if !dirty {
		return nil
	}
	_, err := s.commit(s.ctx, ino)
	return err
}

// change makes a change that has to come after all that was written.
func (s *store) change(ctx context.Context, ino uint64, fn func() (*meta.Inode, error)) (*meta.Inode, error) {
	f := s.use(ino)
	defer s.unuse(f)
	s.lock()
	f.endJournal() // it would be taken away
	s.mu.Unlock()
	if err := s.holdSaved(ctx, f); err != nil {
		return nil, err
	}
	defer func() { <-f.busy }()
	if err := s.saveHeld(f); err != nil {
		return nil, err
	}
	i, err := fn()
	if err != nil {
		return nil, status(err, true)
	}
	s.lock()
	f.saw(i)
	s.mu.Unlock()
	return i, nil
}

// held returns what is held of a part of a file, older before newer, and where all
// of it ends. It says no if that doesn't tell what is in the file: then it has to be
// saved first.
func (s *store) held(ino, off, n uint64) (l []client.Span, end uint64, ok bool) {
	s.lock()
	defer s.mu.Unlock()
	f := s.files[ino]
	if f == nil || !f.dirty() {
		return nil, 0, true
	}
	if f.draft || f.jn.doubt > 0 || !s.c.Leased() { // see sure
		return nil, 0, false
	}
	f.at(off, n, func(x client.Span) {
		a, b := max(uint64(x.Off), off), min(uint64(x.Off)+uint64(len(x.Data)), off+n)
		if a < b {
			l = append(l, client.Span{Off: int64(a - off), Data: x.Data[a-uint64(x.Off) : b-uint64(x.Off)]})
		}
	})
	return l, f.end(), true
}

// changeStep is how far apart the change attributes of two versions are. In
// between are those of a file with data that isn't saved.
const changeStep = 1 << 20

// allSaved says whether the cluster has all there is of a file.
func (s *store) allSaved(ino uint64) bool {
	s.lock()
	defer s.mu.Unlock()
	f := s.files[ino]
	return f == nil || !f.waiting() && f.jn.j == nil
}

// attr is a file's attributes, with what isn't saved yet. newest allows for
// the inode being from before the last change made here.
func (s *store) attr(i *meta.Inode, newest bool) *gonfs.Attr {
	s.lock()
	defer s.mu.Unlock()
	f := s.files[i.Ino]
	if f != nil && newest && f.last != nil && f.last.Version > i.Version {
		i = f.last
	}
	a := &gonfs.Attr{Ino: i.Ino, Parent: i.Parent, Mode: i.Mode, UID: i.UID, GID: i.GID, Size: i.Size, Target: i.Target,
		Nlink: i.Nlink(), Rdev: [2]uint32{uint32(i.Rdev >> 32), uint32(i.Rdev)}, Atime: time.Unix(0, i.AccessTime()), Mtime: time.Unix(0, i.Mtime), Ctime: time.Unix(0, i.Ctime), Change: i.Version * changeStep}
	switch i.Kind {
	case meta.File:
		a.Type = gonfs.FileTypeRegular
	case meta.Dir:
		a.Type = gonfs.FileTypeDirectory
		if i.Parent == 0 {
			a.Parent = rootIno
		}
	case meta.Symlink:
		a.Type = gonfs.FileTypeLink
	case meta.Fifo:
		a.Type = gonfs.FileTypeFIFO
	case meta.Socket:
		a.Type = gonfs.FileTypeSocket
	case meta.CharDev:
		a.Type = gonfs.FileTypeCharacter
	case meta.BlockDev:
		a.Type = gonfs.FileTypeBlock
	}
	if f != nil && f.waiting() {
		defer func() {
			if x := over(f.savingAttrs, f.attrs); x != nil {
				a.Mode, a.UID, a.GID = *cmp.Or(x.Mode, &a.Mode), *cmp.Or(x.UID, &a.UID), *cmp.Or(x.GID, &a.GID)
				if x.Mtime != nil {
					a.Mtime = time.Unix(0, *x.Mtime)
				}
				if x.Atime != nil {
					a.Atime = time.Unix(0, *x.Atime)
				}
				if f.attrsAt.After(a.Ctime) {
					a.Ctime = f.attrsAt
				}
			}
		}()
	}
	if f != nil && f.dirty() {
		a.Size = max(a.Size, f.end())
		if a.Mtime = f.mtime; i.Atime == 0 {
			a.Atime = a.Mtime
		}
		if f.mtime.After(a.Ctime) {
			a.Ctime = f.mtime
		}
		a.Change += min(f.writes, changeStep-1)
	}
	return a
}

// lost drops the data of files that were locked.
func (s *store) lost(was func(ino uint64) bool) {
	s.lock()
	defer s.mu.Unlock()
	had := false
	for _, f := range s.files {
		if f.jn.j != nil {
			// That was the first thing done when the session ended.
			s.taken(f)
			had = true
		}
		if f.punch != nil {
			f.punch() // it mustn't be made without the lock
		}
		if !f.dirty() || !f.locked && !was(f.ino) && !s.locked(f.ino) {
			continue
		}
		s.log.Warn("written data is dropped with the lock it was written under", "file", f.ino, "bytes", f.bytes+f.saveN)
		if f.cancel != nil {
			f.void = true
			f.cancel()
			had = true // it may have been saved
		}
		s.drop(f)
	}
	s.dropped()
	if had {
		s.c.Forget() // the files are other than what is known of them
	}
}

// run saves in the background, until ctx ends.
func (s *store) run(ctx context.Context) {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	took := time.Duration(0)
	for {
		select {
		case <-t.C:
		case <-s.kick:
			// With many files waiting, each write of another would go through all.
			select {
			case <-time.After(4 * took):
			case <-ctx.Done():
				return
			}
		case <-ctx.Done():
			return
		}
		now := time.Now()
		s.lock()
		for ino, f := range s.files {
			if f.jn.j != nil && !f.dirty() && (now.Sub(f.jn.step) > journalIdle || s.c.Tight()) {
				f.endJournal()
			}
			if !f.waiting() && !f.jn.over {
				if f.jn.j == nil && f.users == 0 && now.Sub(f.touched) > remember {
					delete(s.files, ino)
				}
				continue
			}
			due := s.due(f, now)
			if f.draft {
				due = due && len(f.spans) > 0 || now.Sub(f.made) >= saveAfter
			} else if len(f.spans) == 0 {
				due = f.attrs != nil && now.Sub(f.attrsAt) >= attrsAfter || f.jn.over
			}
			if f.queued || !due || now.Before(f.retry) {
				continue
			}
			f.queued = true
			f.users++
			s.todo = append(s.todo, f)
			if s.savers < cap(s.slots) {
				s.savers++
				go s.saver()
			}
		}
		took = time.Since(now)
		s.mu.Unlock()
	}
}

// saver saves what run found, until there is no more. There are only a few, however
// many files wait.
func (s *store) saver() {
	for {
		s.lock()
		if len(s.todo) == 0 {
			s.todo = nil
			s.savers--
			s.mu.Unlock()
			return
		}
		f := s.todo[0]
		s.todo[0] = nil
		s.todo = s.todo[1:]
		s.mu.Unlock()
		s.background(f)
	}
}

func (s *store) background(f *file) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("saving a file failed badly", "file", f.ino, "panic", p, "stack", string(debug.Stack()))
		}
		s.lock()
		f.queued = false
		f.users--
		s.mu.Unlock()
	}()
	s.slots <- struct{}{}
	defer func() { <-s.slots }()
	s.save(s.ctx, f) // it logs what goes wrong
}

// flushAll saves everything.
func (s *store) flushAll() error {
	s.lock()
	var todo []*file
	for _, f := range s.files {
		if f.endJournal(); f.waiting() || f.jn.over {
			todo = append(todo, f)
		}
	}
	s.mu.Unlock()
	errs := make([]error, len(todo))
	var wg sync.WaitGroup
	for n, f := range todo {
		s.slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-s.slots }()
			if err := s.save(s.ctx, f); err != nil {
				errs[n] = fmt.Errorf("file %d wasn't saved: %w", f.ino, err)
			}
		})
	}
	wg.Wait()
	s.ending.Wait()
	return errors.Join(errs...)
}

// setSoon sets attributes of a file that was made here just now. Copying tools
// set them one at a time and then rename the file: they are saved with that,
// with its data, or by themselves in a moment. It says no when they have to be
// set at once: for another file, and when that takes a permission away.
func (s *store) setSoon(i *meta.Inode, set *meta.Attrs) bool {
	s.lock()
	defer s.mu.Unlock()
	f := s.files[i.Ino]
	if f == nil || i.Kind != meta.File || i.Unlinked != 0 || !f.draft && time.Since(f.made) > 10*time.Second {
		return false
	}
	if f.draft && f.savingAttrs == nil && len(f.busy) == 0 { // nobody else sees it
		f.attrs, f.attrsAt = over(f.attrs, set), time.Now()
		return true
	}
	mode := i.Mode
	if x := over(f.savingAttrs, f.attrs); x != nil && x.Mode != nil {
		mode = *x.Mode
	}
	if mode&06000 != 0 || set.Mode != nil && (*set.Mode&06000 != 0 || mode&^*set.Mode != 0) {
		return false
	}
	f.attrs = over(f.attrs, set)
	f.attrsAt = time.Now()
	f.touched = f.attrsAt
	return true
}

// rename moves a file, with the attributes that wait to be saved.
func (s *store) rename(ctx context.Context, r *meta.Rename, ino uint64) (*meta.Inode, error) {
	s.lock()
	f := s.files[ino]
	wait := f != nil && f.waiting()
	s.mu.Unlock()
	if !wait {
		i, err := s.c.Rename(ctx, r)
		return i, status(err, false)
	}
	f = s.use(ino)
	defer s.unuse(f)
	if err := s.holdSaved(ctx, f); err != nil {
		return nil, err
	}
	defer func() { <-f.busy }()
	s.lock()
	f.savingAttrs, f.attrs = over(f.savingAttrs, f.attrs), nil
	a := f.savingAttrs
	s.mu.Unlock()
	r.Attrs, r.Ino = a, ino
	i, err := s.c.Rename(ctx, r)
	s.lock()
	if err != nil {
		f.attrs = over(f.savingAttrs, f.attrs)
	} else {
		f.saw(i)
	}
	f.savingAttrs = nil
	s.mu.Unlock()
	if meta.CodeOf(err) == meta.Changed && a != nil { // the name is another file's
		r.Attrs, r.Ino = nil, 0
		i, err = s.c.Rename(ctx, r)
	}
	return i, status(err, false)
}

const (
	draftWait = 10 * time.Millisecond // after closing it, for what a program does next to it
	draftMost = 20_000
	draftLate = 100 * time.Millisecond // a closed one waits no longer for its turn, or new ones wait
)

// draft returns a file, to be unused, and notes it if the cluster doesn't have
// it. The client can want one saved before the one who made it got to note that.
func (s *store) draft(ino uint64) *file {
	f := s.use(ino)
	s.lock()
	defer s.mu.Unlock()
	if !f.draft && s.c.IsDraft(ino) {
		f.draft, f.made = true, time.Now()
		s.drafts++
	}
	return f
}

// saveDraft saves one if it still is one. Who holds the file saves it before
// anything else, and may then wait for who asks for this: so it isn't waited for
// any longer than that.
func (s *store) saveDraft(ctx context.Context, ino uint64) error {
	f := s.draft(ino)
	defer s.unuse(f)
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	for s.c.IsDraft(ino) {
		select {
		case f.busy <- struct{}{}:
			defer func() { <-f.busy }()
			err := s.saveHeld(f)
			if err != nil && !s.c.IsDraft(ino) {
				return nil // it is a file now, whose content waits for room
			}
			return err
		case <-t.C:
		case <-ctx.Done():
			return fail(gonfs.NFSStatusJukebox, ctx.Err())
		}
	}
	return nil
}

// full says whether there is too much here for more drafts.
func (s *store) full() bool {
	s.lock()
	defer s.mu.Unlock()
	return s.noDrafts || s.drafts >= draftMost || s.total > s.max*3/4
}

// keepUp waits while closed drafts are made faster than they are saved: what a
// machine that dies takes with it has to stay little. cancel ends the wait.
func (s *store) keepUp(cancel <-chan struct{}) {
	for {
		s.lock()
		late := len(s.closed) > 0 && time.Since(s.closed[0].touched) > draftLate
		s.mu.Unlock()
		if !late {
			return
		}
		select {
		case <-time.After(2 * time.Millisecond):
		case <-cancel:
			return
		case <-s.ctx.Done():
			return
		}
	}
}

// closing is to be called when a file was closed. Drafts are saved soon then.
func (s *store) closing(f *file) {
	s.lock()
	f.touched = time.Now()
	if f.draft {
		if s.closed = append(s.closed, f); len(s.closed) == 1 {
			select {
			case s.draftKick <- struct{}{}:
			default:
			}
		}
	}
	s.mu.Unlock()
}

// saveDrafts saves drafts after they were closed, many at once, until ctx ends.
func (s *store) saveDrafts(ctx context.Context) {
	slots := make(chan struct{}, 64)
	for {
		s.lock()
		var f *file
		wait := time.Duration(0)
		if len(s.closed) > 0 {
			f = s.closed[0]
			if wait = draftWait - time.Since(f.touched); s.drafts > draftMost/2 {
				wait = 0
			}
			if wait <= 0 {
				if s.closed = s.closed[1:]; len(s.closed) == 0 {
					s.closed = nil
				}
				f.users++
			}
		}
		s.mu.Unlock()
		if f == nil {
			select {
			case <-s.draftKick:
			case <-ctx.Done():
				return
			}
			continue
		}
		if wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return
			}
			continue
		}
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; s.unuse(f) }()
			s.save(ctx, f) // what fails is tried again by run
		}()
	}
}

// removeDraft drops a file the cluster never had. It says no if it has it.
func (s *store) removeDraft(ctx context.Context, ino uint64) bool {
	f := s.use(ino)
	defer s.unuse(f)
	if s.hold(ctx, f) != nil {
		return false
	}
	defer func() { <-f.busy }()
	s.lock()
	defer s.mu.Unlock()
	if !f.draft || f.opens > 0 {
		return false
	}
	if !s.c.DropDraft(ino) {
		return false
	}
	lost := f.lost
	s.drop(f)
	f.lost, f.draft, f.attrs = lost, false, nil
	s.drafts--
	return true
}

// renameDraft renames one, if nothing else is to be done for that.
func (s *store) renameDraft(ctx context.Context, ino, dir uint64, name string) bool {
	// With little room it is saved first, so that a file it replaces isn't lost.
	if !s.c.IsDraft(ino) || s.c.Tight() {
		return false
	}
	f := s.use(ino)
	defer s.unuse(f)
	if s.hold(ctx, f) != nil {
		return false
	}
	defer func() { <-f.busy }()
	s.lock()
	draft := f.draft
	f.touched = time.Now()
	s.mu.Unlock()
	return draft && s.c.RenameDraft(ino, dir, name)
}
