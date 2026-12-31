// Package logstore keeps a master's log and its promises in plain files.
//
// Everything is appended to one file at a time, in frames with a number and a
// checksum. A frame is there whole or not at all, and one flush makes it and
// all before it durable. Files that are no longer needed are used again, so
// that a flush needs no change to the file system.
package logstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/room"
)

// A frame is a header and then its body, whose first byte is its kind:
//
//	B  what a file begins with: hard state, base and witnesses
//	S  the same as 0.1.0 wrote it. A log that 0.1.0 began has it, and short hard
//	   states, in its oldest files until those are compacted away
//	H  the hard state
//	W  a witness
//	E  entries, which replace all from the first one's index on
//	C  a new base, entries up to which are gone
//	R  a new base, with no entries
const headSize = 24 // magic, length of the body, number, checksum, 0

var (
	magic = []byte("SNLG")
	table = crc32.MakeTable(crc32.Castagnoli)
)

// run is a stretch of entries of one epoch, from index first on.
type run struct{ first, epoch uint64 }

// place is where an entry's data is.
type place struct {
	file *segment
	at   int64
	size uint32
	sum  uint32
	set  bool // see mlog.Entry
}

// isSet marks the size of an entry that is a set of masters.
const isSet = 1 << 31

type segment struct {
	f     *os.File
	path  string
	first uint64 // number of its first frame
	last  uint64 // highest index of an entry in it
}

type Store struct {
	dir     string
	log     *slog.Logger
	every   time.Duration
	size    int64
	minFree uint64

	turn     chan struct{} // who writes has it: see limited
	late     bool          // with turn: nobody waits for that any more. Under mu
	stuck    atomic.Bool   // the same, and it still goes on
	slow     time.Duration
	flushing atomic.Int64 // since when flushLoop does, Unix ns, 0 when not

	// Held by writers, though not while they wait for the disk, and by whatever
	// reads the fields below. Only who has the turn changes them.
	mu     sync.RWMutex
	files  []*segment // the last one is written to
	end    int64      // of what is in it
	next   uint64     // number of the next frame
	hard   mlog.HardState
	exists bool
	base   mlog.Position
	places []place // of the entries after base
	runs   []run   // the same
	last   mlog.Position
	safe   mlog.Position // last, when it was last flushed
	wit    map[string]mlog.Witness
	guess  bool  // while reading: entries up to base were in a file that is gone
	broken error // a write failed, and what is on the disk isn't known
	dirty  bool
	buf    []byte

	reserve *room.Reserve // nil for none
	space   atomic.Int64  // mlog.Room, looked at every now and then
	bad     func() error  // for tests: what writing fails with

	doubt  doubt
	stop   chan struct{}
	closed sync.WaitGroup
}

type Options struct {
	// Every is how often to flush what was written, 0 for before each write
	// returns. The hard state is always flushed at once.
	Every  time.Duration
	Logger *slog.Logger
	// MinFree is the space below which there is None, and with less than twice that
	// there is Little (256 MiB). It is for the active master to refuse what can be
	// left. What gets here is written as long as that works.
	MinFree uint64
	// Reserve is let go of when there is no room at all.
	Reserve *room.Reserve
	// FileSize is about how large each file is (64 MiB).
	FileSize int64
	// Slow is how long a write may take (10 s). Then the one who waits for it gets
	// mlog.ErrStuck.
	Slow time.Duration
	boot string // of this machine, for tests
}

// doubt is what may be wrong with a log, found when it is opened. It is saved in
// the hard state before anything else is.
type doubt int

const (
	none doubt = iota
	// The machine stopped before the last writes were flushed. Entries at the
	// end, and witnesses, may be missing. The hard state isn't.
	tail
	// Something that had been flushed can't be read. What came after it is gone,
	// a promise perhaps too.
	damage
)

func Open(dir string, o Options) (*Store, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.MinFree == 0 {
		o.MinFree = 256 << 20
	}
	if o.FileSize == 0 {
		o.FileSize = 64 << 20
	}
	if o.Slow == 0 {
		o.Slow = 10 * time.Second
	}
	if o.boot == "" {
		o.boot = bootID()
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, log: o.Logger, every: o.Every, size: o.FileSize, minFree: o.MinFree, reserve: o.Reserve, bad: func() error { return nil },
		wit: map[string]mlog.Witness{}, stop: make(chan struct{}), turn: make(chan struct{}, 1), slow: o.Slow}
	// While the log may hold what isn't flushed, a file says on which boot of
	// the machine. A process that is killed loses nothing: the system has it.
	mark := filepath.Join(dir, "unflushed")
	was, err := os.ReadFile(mark)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && (o.boot == "" || string(was) != o.boot) {
		s.doubt = tail
	}
	if err := s.load(); err != nil {
		s.closeFiles()
		return nil, err
	}
	if s.guess {
		s.closeFiles()
		return nil, fmt.Errorf("the log in %s lacks entries before %d", dir, s.base.Index+1)
	}
	// What a process wrote before it was killed is still to be flushed.
	if n := len(s.files); n > 0 {
		if err := flush(s.files[n-1].f); err != nil {
			s.closeFiles()
			return nil, err
		}
	}
	s.safe = s.last
	if s.doubt == damage || s.doubt == tail && s.exists {
		s.log.Warn("the log may lack the last changes", "damaged", s.doubt == damage, "last", s.last)
		s.hard.Tail = s.doubt == tail && (s.hard.Tail || !s.hard.Recovering)
		s.hard.Recovering = true
		s.exists = true
	}
	if len(s.files) == 0 || s.doubt != none || s.end >= s.size {
		s.mu.Lock()
		err := s.roll()
		s.mu.Unlock()
		if err != nil {
			s.closeFiles()
			return nil, err
		}
	}
	if s.every > 0 {
		if err = writeFile(mark, []byte(o.boot)); err == nil {
			err = syncDir(dir)
		}
	} else if err = os.Remove(mark); errors.Is(err, os.ErrNotExist) {
		err = nil
	} else if err == nil {
		err = syncDir(dir)
	}
	if err != nil {
		s.closeFiles()
		return nil, err
	}
	s.look()
	s.closed.Go(s.looking)
	if s.every > 0 {
		s.closed.Go(s.flushLoop)
	}
	return s, nil
}

func bootID() string {
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		return strings.TrimSpace(string(b))
	}
	id, _ := bootSession()
	return id
}

func writeFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Sync(), f.Close())
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (s *Store) closeFiles() {
	for _, f := range s.files {
		f.f.Close()
	}
}

func (s *Store) Close() error {
	close(s.stop)
	s.closed.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.closeFiles()
	if s.broken != nil {
		return s.broken
	}
	if err := flush(s.files[len(s.files)-1].f); err != nil {
		return err
	}
	if s.broken = errors.New("the log is closed"); s.every == 0 {
		return nil
	}
	if err := os.Remove(filepath.Join(s.dir, "unflushed")); err != nil {
		return err
	}
	return syncDir(s.dir)
}

func (s *Store) flushLoop() {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-s.stop:
			return
		}
		// Writing goes on meanwhile. roll flushes a file it leaves.
		s.mu.Lock()
		f, dirty, last := s.files[len(s.files)-1], s.dirty && s.broken == nil, s.last
		s.dirty = false
		s.mu.Unlock()
		if !dirty {
			continue
		}
		s.flushing.Store(time.Now().UnixNano())
		err := flush(f.f)
		s.flushing.Store(0)
		s.mu.Lock()
		if err == nil {
			s.safe = last
		} else if !errors.Is(err, os.ErrClosed) { // roll flushed it
			s.breaks(err)
		}
		s.mu.Unlock()
	}
}

// limited has fn write, with mu held, and waits for it only so long. A disk that
// hangs would otherwise have the master wait with all it knows locked: it could
// neither work nor make way for another. What fn wrote then doesn't count, even if
// it gets to the disk later: the next frame goes over it, as after a crash. Until
// fn is done nothing else is written.
func (s *Store) limited(fn func() error) error {
	if at := s.flushing.Load(); s.stuck.Load() || at != 0 && time.Since(time.Unix(0, at)) > s.slow {
		return mlog.ErrStuck
	}
	t := time.NewTimer(s.slow)
	defer t.Stop()
	select {
	case s.turn <- struct{}{}:
	case <-t.C:
		return mlog.ErrStuck
	}
	done := make(chan error, 1)
	go func() {
		s.mu.Lock()
		err := fn()
		if s.late {
			s.log.Warn("the disk of the log answers again", "in", s.dir)
		}
		s.late = false
		s.stuck.Store(false)
		done <- err
		s.mu.Unlock()
		<-s.turn
	}()
	select {
	case err := <-done:
		return err
	case <-t.C:
	}
	s.mu.Lock() // fn doesn't hold it while it waits for the disk
	defer s.mu.Unlock()
	select {
	case err := <-done: // just now
		return err
	default:
	}
	s.late = true
	s.stuck.Store(true)
	s.log.Error("the disk of the log doesn't answer", "in", s.dir, "for", s.slow)
	return mlog.ErrStuck
}

// disk does something that can take long, without mu.
func (s *Store) disk(fn func() error) error {
	s.mu.Unlock()
	defer s.mu.Lock()
	return fn()
}

// breaks ends all writing. After a flush failed, trying again may succeed
// without the data being there. mu is held.
func (s *Store) breaks(err error) error {
	if s.broken == nil {
		s.broken = fmt.Errorf("writing the log: %w", err)
		s.log.Error("the log can't be written", "error", err)
	}
	return s.broken
}

func u64(b []byte) uint64 { return binary.BigEndian.Uint64(b) }
func put(b []byte, v ...uint64) []byte {
	for _, x := range v {
		b = binary.BigEndian.AppendUint64(b, x)
	}
	return b
}

// name of the file whose first frame has a number.
func (s *Store) name(first uint64) string {
	return filepath.Join(s.dir, fmt.Sprintf("log-%016x", first))
}

func (s *Store) load() error {
	names, err := filepath.Glob(filepath.Join(s.dir, "log-*"))
	if err != nil {
		return err
	}
	slices.Sort(names)
	for i, path := range names {
		var first uint64
		if _, err := fmt.Sscanf(filepath.Base(path), "log-%016x", &first); err != nil {
			return fmt.Errorf("%s: what is this?", path)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		seg := &segment{f: f, path: path, first: first}
		b, err := io.ReadAll(f)
		if err != nil {
			f.Close()
			return fmt.Errorf("%s: %w", path, err)
		}
		if i > 0 && first != s.next {
			// The file before this one was flushed before this one was begun.
			f.Close()
			return s.damaged(names[i:], fmt.Sprintf("%s follows frame %d", path, s.next-1))
		}
		if i == 0 {
			s.next = first
		}
		s.files = append(s.files, seg)
		n := 0
		for {
			body, ok := frame(b[n:], s.next)
			if !ok {
				break
			}
			if s.next == first && body[0] != 'B' && body[0] != 'S' {
				return fmt.Errorf("%s doesn't begin as it should", path)
			}
			if err := s.replay(seg, body, int64(n)+headSize); err != nil {
				return fmt.Errorf("%s, frame %d: %w", path, s.next, err)
			}
			n += headSize + len(body)
			s.next++
		}
		s.end = int64(n)
		// Beyond the end are zeros, frames from when the file was used before,
		// and one that was being written. A later one than that was only
		// written after the missing one was flushed, unless flushing is late.
		if after(b[n:], s.next) {
			if s.doubt == none {
				if err := writeFile(filepath.Join(s.dir, "bad-"+filepath.Base(path)), b); err != nil {
					return err
				}
			}
			if err := errors.Join(f.Truncate(int64(n)), f.Sync()); err != nil {
				return err
			}
			return s.damaged(names[i+1:], fmt.Sprintf("%s can't be read at %d", path, n))
		}
		if n == 0 { // the process ended while it was begun
			s.files = s.files[:len(s.files)-1]
			f.Close()
			if i < len(names)-1 {
				return s.damaged(names[i:], path+" is empty")
			}
			return os.Remove(path)
		}
	}
	return nil
}

// damaged goes on with what could be read. The rest is kept under another name.
func (s *Store) damaged(rest []string, why string) error {
	if s.doubt == none {
		s.doubt = damage
	}
	s.log.Error("the log is incomplete", "why", why, "left_out", len(rest))
	for _, p := range rest {
		if err := os.Rename(p, filepath.Join(s.dir, "bad-"+filepath.Base(p))); err != nil {
			return err
		}
	}
	return syncDir(s.dir)
}

// frame returns the body of the frame at the start of b, if it is the one with
// a number.
func frame(b []byte, number uint64) ([]byte, bool) {
	if len(b) < headSize || string(b[:4]) != string(magic) || u64(b[8:]) != number {
		return nil, false
	}
	n := int(binary.BigEndian.Uint32(b[4:]))
	if n < 1 || n > len(b)-headSize {
		return nil, false
	}
	b = b[:headSize+n]
	if crc32.Update(crc32.Checksum(b[:16], table), table, b[headSize:]) != binary.BigEndian.Uint32(b[16:]) {
		return nil, false
	}
	return b[headSize:], true
}

// after reports whether b has a frame with a number above one.
func after(b []byte, number uint64) bool {
	for {
		i := bytes.Index(b, magic)
		if i < 0 {
			return false
		}
		b = b[i:]
		if len(b) >= headSize {
			if n := u64(b[8:]); n > number {
				if _, ok := frame(b, n); ok {
					return true
				}
			}
		}
		b = b[4:]
	}
}

func position(b []byte) mlog.Position { return mlog.Position{Epoch: u64(b), Index: u64(b[8:])} }

func (s *Store) replay(seg *segment, body []byte, at int64) error {
	b := body[1:]
	switch body[0] {
	case 'B', 'S':
		n := 9
		if body[0] == 'B' {
			n, b = int(binary.BigEndian.Uint32(b)), b[4:]
		}
		s.hard, s.exists = decodeHard(b[:n]), b[n] == 1
		b = b[n+1:]
		base := position(b)
		if len(s.files) == 1 {
			s.base, s.last = base, base
		}
		for b = b[16:]; len(b) > 0; b = b[1+int(b[0])+24:] {
			s.wit[string(b[1:1+b[0]])] = decodeWitness(b[1+b[0]:])
		}
	case 'H':
		s.hard, s.exists = decodeHard(b), true
	case 'W':
		s.wit[string(b[24:])] = decodeWitness(b)
	case 'E':
		at++
		for i := 0; len(b) > 0; i++ {
			p := mlog.Position{Index: u64(b), Epoch: u64(b[8:])}
			n := binary.BigEndian.Uint32(b[16:])
			set := n&isSet != 0
			n &^= isSet
			if i == 0 {
				if s.guess && p.Index <= s.base.Index || p.Index > s.last.Index+1 && len(s.files) == 1 && len(s.places) == 0 {
					// Entries before it were in a file that is gone. They are all
					// before a base that comes later.
					s.base, s.places, s.runs = mlog.Position{Index: p.Index - 1}, nil, nil
					s.last, s.guess = s.base, true
				}
				if p.Index <= s.base.Index || p.Index > s.last.Index+1 {
					return fmt.Errorf("entry %d doesn't fit a log from %v to %v", p.Index, s.base, s.last)
				}
				s.cut(p.Index)
			}
			s.extend(p, place{seg, at + 24, n, binary.BigEndian.Uint32(b[20:]), set})
			b, at = b[24+n:], at+24+int64(n)
		}
	case 'C':
		s.compacted(position(b))
	case 'R':
		s.reset(position(b))
	default:
		return fmt.Errorf("unknown kind %q", body[0])
	}
	return nil
}

func encodeHard(b []byte, h mlog.HardState) []byte {
	k := byte(0)
	if h.Recovering {
		if k = 1; h.Tail {
			k = 2
		}
	}
	numbered := uint64(0)
	if h.Numbered {
		numbered = 1
	}
	b = put(append(put(b, h.Promised), k), h.Disk, numbered, uint64(h.Number), h.Settled, h.Gone.Epoch, h.Gone.Index)
	return append(b, h.Founding...)
}
func decodeHard(b []byte) mlog.HardState {
	h := mlog.HardState{Promised: u64(b), Recovering: b[8] > 0, Tail: b[8] == 2}
	if b = b[9:]; len(b) >= 48 { // less from 0.1.0, and then there is a later one
		h.Disk, h.Numbered, h.Number, h.Settled = u64(b), u64(b[8:]) == 1, uint32(u64(b[16:])), u64(b[24:])
		h.Gone, h.Founding = position(b[32:]), string(b[48:])
	}
	return h
}
func encodeWitness(b []byte, w mlog.Witness) []byte {
	return put(b, w.Promised, w.Last.Epoch, w.Last.Index)
}
func decodeWitness(b []byte) mlog.Witness {
	return mlog.Witness{Promised: u64(b), Last: position(b[8:])}
}

// cut forgets the entries from index on.
func (s *Store) cut(index uint64) {
	s.places = s.places[:index-s.base.Index-1]
	for len(s.runs) > 0 && s.runs[len(s.runs)-1].first >= index {
		s.runs = s.runs[:len(s.runs)-1]
	}
}

func (s *Store) extend(p mlog.Position, at place) {
	if len(s.runs) == 0 || s.runs[len(s.runs)-1].epoch != p.Epoch {
		s.runs = append(s.runs, run{p.Index, p.Epoch})
	}
	s.places = append(s.places, at)
	s.last = p
	at.file.last = max(at.file.last, p.Index)
}

func (s *Store) compacted(base mlog.Position) {
	if s.guess && base.Index >= s.base.Index {
		if s.guess = false; base.Index == s.base.Index {
			if s.base = base; len(s.places) == 0 {
				s.last = base
			}
			return
		}
	}
	if base.Index <= s.base.Index {
		return
	}
	if base.Index >= s.last.Index {
		s.base, s.last, s.places, s.runs = base, base, nil, nil
		return
	}
	s.places = slices.Clone(s.places[base.Index-s.base.Index:])
	s.base = base
	for len(s.runs) > 1 && s.runs[1].first <= base.Index+1 {
		s.runs = s.runs[1:]
	}
}

// begin starts a frame in buf, and end completes it.
func (s *Store) begin(kind byte) []byte {
	b := append(s.buf[:0], magic...)
	b = append(b, 0, 0, 0, 0)
	b = put(b, s.next)
	return append(b, 0, 0, 0, 0, 0, 0, 0, 0, kind)
}

func (s *Store) write(b []byte, now bool) (at int64, err error) {
	if s.broken != nil {
		return 0, s.broken
	}
	binary.BigEndian.PutUint32(b[4:], uint32(len(b)-headSize))
	binary.BigEndian.PutUint32(b[16:], crc32.Update(crc32.Checksum(b[:16], table), table, b[headSize:]))
	if s.buf = b; cap(b) > 4<<20 {
		s.buf = nil
	}
	f, at := s.files[len(s.files)-1], s.end
	put := func() error {
		if err := s.bad(); err != nil {
			return err
		}
		_, err := f.f.WriteAt(b, at)
		return err
	}
	err = s.disk(func() error {
		err := put()
		if room.Lacks(err) && s.reserve.Release() {
			err = put()
		}
		return err
	})
	if room.Lacks(err) {
		// Some of it may be there, which doesn't count, as after a crash. The next
		// frame has the same number and goes over it.
		s.space.Store(int64(mlog.None))
		return 0, fmt.Errorf("%w: %w", mlog.ErrNoRoom, err)
	} else if err != nil {
		return 0, s.breaks(err)
	}
	if now || s.every == 0 {
		if err := s.disk(func() error { return flush(f.f) }); err != nil {
			return 0, s.breaks(err)
		}
	}
	if s.late {
		return 0, mlog.ErrStuck
	}
	if now || s.every == 0 {
		s.dirty, s.safe = false, s.last
	} else {
		s.dirty = true
	}
	s.next++
	s.end += int64(len(b))
	return at + headSize, nil
}

// roll goes on in another file. The one before is flushed first, so that only
// the last can lack anything.
func (s *Store) roll() error {
	if len(s.files) > 0 {
		f := s.files[len(s.files)-1].f
		if err := s.disk(func() error { return flush(f) }); err != nil {
			return s.breaks(err)
		}
	}
	seg := &segment{path: s.name(s.next), first: s.next}
	err := s.disk(func() (err error) {
		err = os.Rename(filepath.Join(s.dir, "spare"), seg.path)
		if err == nil {
			seg.f, err = os.OpenFile(seg.path, os.O_RDWR, 0)
		} else if errors.Is(err, os.ErrNotExist) {
			seg.f, err = os.OpenFile(seg.path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
			if err == nil && s.every == 0 {
				if err = fill(seg.f, s.size); room.Lacks(err) {
					err = seg.f.Truncate(0) // it is only slower without
				}
			}
		}
		return err
	})
	if err != nil {
		if seg.f != nil {
			seg.f.Close()
			os.Remove(seg.path)
		}
		if room.Lacks(err) {
			return fmt.Errorf("%w: %w", mlog.ErrNoRoom, err)
		}
		return s.breaks(err)
	}
	was := s.end
	s.files = append(s.files, seg)
	s.end = 0
	hard := encodeHard(nil, s.hard)
	b := binary.BigEndian.AppendUint32(s.begin('B'), uint32(len(hard)))
	b = append(append(b, hard...), 0)
	if s.exists {
		b[len(b)-1] = 1
	}
	b = put(b, s.base.Epoch, s.base.Index)
	for _, p := range slices.Sorted(maps.Keys(s.wit)) {
		b = append(append(b, byte(len(p))), p...)
		b = encodeWitness(b, s.wit[p])
	}
	if _, err := s.write(b, true); err != nil {
		if errors.Is(err, mlog.ErrNoRoom) || errors.Is(err, mlog.ErrStuck) { // on in the file before, for now
			s.files, s.end = s.files[:len(s.files)-1], was
			seg.f.Close()
			if e := os.Remove(seg.path); e != nil {
				return s.breaks(errors.Join(err, e))
			}
		}
		return err
	}
	if err := s.disk(func() error { return syncDir(s.dir) }); err != nil {
		return s.breaks(err)
	}
	s.tidy()
	return nil
}

// fill writes zeros. Overwriting them later changes nothing but data, which one
// flush of the disk is enough for.
func fill(f *os.File, size int64) error {
	b := make([]byte, 1<<20)
	for at := int64(0); at < size; at += int64(len(b)) {
		if _, err := f.WriteAt(b[:min(int64(len(b)), size-at)], at); err != nil {
			return err
		}
	}
	return f.Sync()
}

// tidy drops files with nothing in them that is needed. Every file begins with
// all there is but the entries.
func (s *Store) tidy() {
	for len(s.files) > 1 && s.files[0].last <= s.base.Index {
		old := s.files[0]
		s.files = s.files[1:]
		if err := s.disk(func() error {
			old.f.Close()
			spare := filepath.Join(s.dir, "spare")
			_, err := os.Stat(spare)
			if fi, e := os.Stat(old.path); s.every == 0 && errors.Is(err, os.ErrNotExist) && e == nil && fi.Size() >= s.size {
				return os.Rename(old.path, spare)
			}
			return os.Remove(old.path)
		}); err != nil {
			s.log.Warn("removing an old part of the log", "file", old.path, "error", err)
		}
	}
}

// Room is how much there is on the disk: see mlog.KnowsRoom.
func (s *Store) Room() mlog.Room { return mlog.Room(s.space.Load()) }

// look sees how much room there is, and says so when that changes.
func (s *Store) look() {
	free, err := room.Free(s.dir)
	if err != nil {
		return
	}
	now := mlog.Enough
	switch {
	case free < s.minFree:
		now = mlog.None
	case free < 2*s.minFree:
		now = mlog.Little
	}
	was := mlog.Room(s.space.Swap(int64(now)))
	mib := free >> 20
	switch {
	case now == was:
	case now == mlog.None:
		s.log.Error("a master's disk is nearly full: when that is so on most of them nothing can be written to the cluster any more", "in", s.dir, "free_mib", mib, "needs_mib", s.minFree>>20)
	case now == mlog.Little && was == mlog.Enough:
		s.log.Warn("a master's disk is filling up", "in", s.dir, "free_mib", mib, "needs_mib", s.minFree>>20)
	case now < was:
		s.log.Info("there is room on the master's disk again", "in", s.dir, "free_mib", mib)
	}
	if s.reserve != nil {
		if err := s.reserve.Restore(s.minFree); err != nil {
			s.log.Warn("making the reserve again", "error", err)
		}
	}
}

func (s *Store) looking() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.look()
		case <-s.stop:
			return
		}
	}
}

func (s *Store) Load() (hs mlog.HardState, exists bool, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hard, s.exists, nil
}

func (s *Store) SaveHard(h mlog.HardState) error {
	return s.limited(func() error {
		if _, err := s.write(encodeHard(s.begin('H'), h), true); err != nil {
			return err
		}
		s.hard, s.exists = h, true
		return nil
	})
}

func (s *Store) Append(entries []mlog.Entry) error {
	return s.limited(func() error {
		first := entries[0].Index
		if first <= s.base.Index || first > s.last.Index+1 {
			return fmt.Errorf("entry %d doesn't fit a log from %v to %v", first, s.base, s.last)
		}
		if s.end >= s.size {
			if err := s.roll(); err != nil {
				return err
			}
		}
		b := s.begin('E')
		places, set := make([]place, len(entries)), false
		for i, e := range entries {
			if e.Index != first+uint64(i) {
				return fmt.Errorf("entry %d is out of order", e.Index)
			}
			b = put(b, e.Index, e.Epoch)
			sum := crc32.Checksum(e.Data, table)
			size := uint32(len(e.Data))
			if e.Set {
				size, set = size|isSet, true
			}
			b = binary.BigEndian.AppendUint32(b, size)
			b = binary.BigEndian.AppendUint32(b, sum)
			places[i] = place{at: int64(len(b)) - headSize, size: uint32(len(e.Data)), sum: sum, set: e.Set}
			b = append(b, e.Data...)
		}
		at, err := s.write(b, set)
		if err != nil {
			return err
		}
		s.cut(first)
		for i, e := range entries {
			places[i].file = s.files[len(s.files)-1]
			places[i].at += at
			s.extend(mlog.Position{Epoch: e.Epoch, Index: e.Index}, places[i])
		}
		return nil
	})
}

func (s *Store) Read(index uint64, maxBytes int) (out []mlog.Entry, err error) {
	// Where they all are at one moment, and then they are read without mu.
	s.mu.RLock()
	var at []place
	var epochs []uint64
	first := index
	for size := 0; index > s.base.Index && index <= s.last.Index && (len(at) == 0 || size < maxBytes); index++ {
		p := s.places[index-s.base.Index-1]
		if size += int(p.size) + 16; len(at) > 0 && size > maxBytes {
			break
		}
		epoch, _ := s.epochAt(index)
		at, epochs = append(at, p), append(epochs, epoch)
	}
	s.mu.RUnlock()
	for len(out) < len(at) {
		// Entries that follow each other in a file are read together.
		l := at[len(out):]
		n, end := 1, l[0].at+int64(l[0].size)
		for n < len(l) && l[n].file == l[0].file && l[n].at >= end && l[n].at-end <= 1024 {
			end = l[n].at + int64(l[n].size)
			n++
		}
		b := make([]byte, end-l[0].at)
		if len(b) > 0 {
			if _, err := l[0].file.f.ReadAt(b, l[0].at); errors.Is(err, os.ErrClosed) {
				return nil, nil // compacted meanwhile
			} else if err != nil {
				return nil, fmt.Errorf("entry %d: %w", first+uint64(len(out)), err)
			}
		}
		for _, q := range l[:n] {
			e := mlog.Entry{Index: first + uint64(len(out)), Epoch: epochs[len(out)], Set: q.set}
			if q.size > 0 {
				e.Data = b[q.at-l[0].at:][:q.size:q.size]
			}
			if crc32.Checksum(e.Data, table) != q.sum {
				return nil, fmt.Errorf("entry %d is damaged", e.Index)
			}
			out = append(out, e)
		}
	}
	return out, nil
}

func (s *Store) EpochAt(index uint64) (uint64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.epochAt(index)
}

func (s *Store) epochAt(index uint64) (uint64, bool) {
	if index == s.base.Index {
		return s.base.Epoch, true
	}
	if index < s.base.Index || index > s.last.Index {
		return 0, false
	}
	for i := len(s.runs) - 1; i >= 0; i-- {
		if s.runs[i].first <= index {
			return s.runs[i].epoch, true
		}
	}
	return 0, false
}

func (s *Store) Last() mlog.Position { s.mu.RLock(); defer s.mu.RUnlock(); return s.last }

// Flushed is the end of what a power cut would leave, or an earlier one.
func (s *Store) Flushed() mlog.Position {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.every == 0 {
		return s.last
	}
	return s.safe
}

func (s *Store) Base() mlog.Position { s.mu.RLock(); defer s.mu.RUnlock(); return s.base }

func (s *Store) Compact(index uint64) error {
	return s.limited(func() error {
		if index <= s.base.Index {
			return nil
		}
		epoch, ok := s.epochAt(index)
		if !ok {
			return fmt.Errorf("compacting to %d, beyond %v", index, s.last)
		}
		base := mlog.Position{Epoch: epoch, Index: index}
		if _, err := s.write(put(s.begin('C'), base.Epoch, base.Index), true); err != nil {
			return err
		}
		s.compacted(base)
		s.tidy()
		return nil
	})
}

func (s *Store) Reset(base mlog.Position) error {
	return s.limited(func() error {
		if _, err := s.write(put(s.begin('R'), base.Epoch, base.Index), true); err != nil {
			return err
		}
		s.reset(base)
		s.tidy()
		return nil
	})
}

func (s *Store) reset(base mlog.Position) {
	s.base, s.last, s.places, s.runs, s.guess = base, base, nil, nil, false
	for _, f := range s.files {
		f.last = 0 // nothing in it counts, whatever its index
	}
}

func (s *Store) SaveWitness(peer string, w mlog.Witness) error {
	return s.limited(func() error {
		if _, err := s.write(append(encodeWitness(s.begin('W'), w), peer...), false); err != nil {
			return err
		}
		s.wit[peer] = w
		return nil
	})
}

func (s *Store) Witness(peer string) (mlog.Witness, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	w, ok := s.wit[peer]
	return w, ok
}
