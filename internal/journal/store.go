// Package journal is what a chunk server keeps of files' journals, and how the
// active master takes one into its file: see docs/journals.md.
package journal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

const (
	segment = 4 << 20  // a file of a journal is no longer than about this
	most    = 64 << 20 // of one journal that isn't in the file yet
	header  = 20       // before each change: number 8, length 4, checksum 4, that of these 4
)

var (
	// ErrUnknown is for a journal that isn't here. It never will be again: only
	// Create makes one.
	ErrUnknown = errors.New("there is no such journal")
	// ErrSealed is for adding to one that takes no more.
	ErrSealed = errors.New("the journal is sealed")
	errFull   = errors.New("the journal is full")
)

// Store has the journals on one disk. Each is a folder with its changes in files,
// named by the first one in it. Nothing in them is ever changed.
type Store struct {
	dir   string
	every time.Duration // how often what was added is flushed, 0 for each time
	stop  chan struct{}
	done  chan struct{}

	// Room returns an error if there is none for another n bytes, nil for as if
	// there always is. It is to be set before anything is added.
	Room func(n int) error

	writes atomic.Uint64
	bytes  atomic.Int64

	mu sync.Mutex
	m  map[meta.JournalID]*journal
}

// Writes is how often something was added since Open.
func (s *Store) Writes() uint64 { return s.writes.Load() }

// Size is how many bytes all of them take.
func (s *Store) Size() int64 { return s.bytes.Load() }

type journal struct {
	dir string
	at  time.Time

	mu     sync.Mutex
	broken bool // something went wrong with the disk
	live   bool // made by this process, and nothing went wrong since: it can be added to
	gone   bool
	last   uint64
	sum    uint32 // of the last
	f      *os.File
	size   int64 // of f
	all    int64
	files  []part
	synced bool
}

type part struct {
	first uint64
	size  int64
}

type (
	State  = wire.JournalState
	Change = wire.JournalChange
)

// Open opens those in a folder. every is as for chunks.
func Open(dir string, every time.Duration) (*Store, error) {
	s := &Store{dir: dir, every: every, stop: make(chan struct{}), done: make(chan struct{}), m: map[meta.JournalID]*journal{}}
	l, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range l {
		if id, ok := meta.ParseJournalID(e.Name()); ok {
			j := &journal{dir: filepath.Join(dir, e.Name())}
			if i, err := e.Info(); err == nil {
				j.at = i.ModTime()
			}
			files, _ := os.ReadDir(j.dir)
			for _, f := range files {
				if i, err := f.Info(); err == nil {
					j.all += i.Size()
				}
			}
			s.bytes.Add(j.all)
			s.m[id] = j
		}
	}
	go s.flushing()
	return s, nil
}

func (s *Store) Close() {
	close(s.stop)
	<-s.done
	s.flush()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.m {
		j.mu.Lock()
		j.live = false
		j.shut()
		j.mu.Unlock()
	}
}

func (s *Store) flushing() {
	defer close(s.done)
	if s.every <= 0 {
		<-s.stop
		return
	}
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.flush()
		case <-s.stop:
			return
		}
	}
}

func (s *Store) flush() {
	s.mu.Lock()
	l := make([]*journal, 0, len(s.m))
	for _, j := range s.m {
		l = append(l, j)
	}
	s.mu.Unlock()
	for _, j := range l {
		j.mu.Lock()
		f := j.f
		if j.synced {
			f = nil
		}
		j.synced = true
		j.mu.Unlock()
		if f != nil {
			if err := f.Sync(); err != nil && !errors.Is(err, os.ErrClosed) {
				j.mu.Lock()
				j.live, j.broken = false, true // nobody knows what is on the disk now
				j.mu.Unlock()
			}
		}
	}
}

func (s *Store) get(id meta.JournalID) (*journal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.m[id]; j != nil {
		return j, nil
	}
	return nil, ErrUnknown
}

// Create makes one.
func (s *Store) Create(id meta.JournalID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[id] != nil {
		return errors.New("there is such a journal")
	}
	j := &journal{dir: filepath.Join(s.dir, id.String()), at: time.Now(), live: true, synced: true}
	if err := os.MkdirAll(j.dir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(j.dir, "boot"), []byte(boot()), 0600); err != nil {
		os.RemoveAll(j.dir)
		return err
	}
	if s.every <= 0 {
		if err := errors.Join(meta.SyncDir(j.dir), meta.SyncDir(s.dir)); err != nil {
			return err
		}
	}
	s.m[id] = j
	return nil
}

var table = crc32.MakeTable(crc32.Castagnoli)

// Add adds change n, which has to follow the last. All up to upto are in the
// file, and not needed here any more. The same one again is no error. Without
// room nothing of it is written, and the journal stays as it is.
func (s *Store) Add(id meta.JournalID, n, upto uint64, body []byte) error {
	j, err := s.get(id)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	sum := crc32.Checksum(body, table)
	switch {
	case !j.live:
		return ErrSealed
	case n == j.last && n > 0 && sum == j.sum:
		return nil
	case n != j.last+1:
		return fmt.Errorf("the journal is at %d, and can't take %d", j.last, n)
	}
	s.bytes.Add(-j.drop(upto))
	if j.all+int64(len(body)) > most {
		return errFull
	}
	if s.Room != nil {
		if err := s.Room(header + len(body)); err != nil {
			return err
		}
	}
	if j.f == nil || j.size >= segment {
		if err := j.next(n, s.every <= 0); err != nil {
			j.live = false
			return err
		}
	}
	b := make([]byte, header, header+len(body))
	binary.BigEndian.PutUint64(b, n)
	binary.BigEndian.PutUint32(b[8:], uint32(len(body)))
	binary.BigEndian.PutUint32(b[12:], sum)
	binary.BigEndian.PutUint32(b[16:], crc32.Checksum(b[:16], table))
	b = append(b, body...)
	s.writes.Add(1)
	_, err = j.f.WriteAt(b, j.size)
	if err == nil && s.every <= 0 {
		err = j.f.Sync()
	}
	if err != nil {
		j.live = false // some of it may be there
		return err
	}
	j.synced = s.every <= 0
	j.size += int64(len(b))
	j.all += int64(len(b))
	s.bytes.Add(int64(len(b)))
	j.files[len(j.files)-1].size = j.size
	j.last, j.sum = n, sum
	return nil
}

func name(first uint64) string { return fmt.Sprintf("%016x", first) }

func (j *journal) shut() {
	if j.f != nil {
		j.f.Close()
		j.f = nil
	}
}

// next begins a file.
func (j *journal) next(first uint64, sync bool) error {
	if j.f != nil {
		if err := j.f.Sync(); err != nil {
			return err
		}
		j.shut()
	}
	f, err := os.OpenFile(filepath.Join(j.dir, name(first)), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	j.f, j.size = f, 0
	j.files = append(j.files, part{first: first})
	if sync {
		return meta.SyncDir(j.dir)
	}
	return nil
}

// drop deletes files with nothing after upto, and returns how much that was.
func (j *journal) drop(upto uint64) (n int64) {
	for len(j.files) > 1 && j.files[1].first <= upto+1 {
		os.Remove(filepath.Join(j.dir, name(j.files[0].first)))
		n += j.files[0].size
		j.files = j.files[1:]
	}
	j.all -= n
	return n
}

// Seal has a journal take no more, and says what is there.
func (s *Store) Seal(id meta.JournalID) (st State, err error) {
	j, err := s.get(id)
	if err != nil {
		return st, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.gone {
		return st, ErrUnknown
	}
	was, last := j.live, j.last
	j.live = false
	j.shut()
	good, err := j.each(0, func(c Change) bool {
		if st.First == 0 {
			st.First = c.N
		}
		st.Last = c.N
		return true
	})
	if err != nil {
		return State{}, err
	}
	b, _ := os.ReadFile(filepath.Join(j.dir, "boot"))
	same := len(b) > 0 && string(b) == boot()
	st.Whole = good && same && !j.broken && (!was || st.Last == last)
	return st, nil
}

// each goes through the changes after one, until fn returns false. It says whether
// all that is there could be read, but for one that was being written at the end.
func (j *journal) each(after uint64, fn func(Change) bool) (good bool, err error) {
	l, err := os.ReadDir(j.dir)
	if err != nil {
		return false, err
	}
	var firsts []uint64
	for _, e := range l {
		if n, err := strconv.ParseUint(e.Name(), 16, 64); err == nil && len(e.Name()) == 16 {
			firsts = append(firsts, n)
		}
	}
	slices.Sort(firsts)
	next := uint64(0)
	for k, first := range firsts {
		if k+1 < len(firsts) && firsts[k+1] <= after+1 {
			continue
		}
		if next != 0 && first != next {
			return false, nil
		}
		next = first
		b, err := os.ReadFile(filepath.Join(j.dir, name(first)))
		if err != nil {
			return false, err
		}
		for len(b) > 0 {
			if len(b) < header {
				return k == len(firsts)-1, nil
			}
			if crc32.Checksum(b[:16], table) != binary.BigEndian.Uint32(b[16:]) || binary.BigEndian.Uint64(b) != next {
				return false, nil
			}
			n := int(binary.BigEndian.Uint32(b[8:]))
			if len(b) < header+n {
				return k == len(firsts)-1, nil
			}
			body := b[header : header+n : header+n]
			if crc32.Checksum(body, table) != binary.BigEndian.Uint32(b[12:]) {
				return false, nil
			}
			if next > after && !fn(Change{N: next, Body: body}) {
				return true, nil
			}
			b = b[header+n:]
			next++
		}
	}
	return true, nil
}

// Read returns changes after one, of a sealed journal: at least one if there is
// any, and not many more bytes than size.
func (s *Store) Read(id meta.JournalID, after uint64, size int) (l []Change, err error) {
	j, err := s.get(id)
	if err != nil {
		return nil, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.live || j.gone {
		return nil, errors.New("the journal isn't sealed")
	}
	_, err = j.each(after, func(c Change) bool {
		l = append(l, Change{N: c.N, Body: bytes.Clone(c.Body)})
		size -= len(c.Body)
		return size > 0
	})
	return l, err
}

// Drop deletes a journal.
func (s *Store) Drop(id meta.JournalID) error {
	s.mu.Lock()
	j := s.m[id]
	delete(s.m, id)
	s.mu.Unlock()
	if j == nil {
		return ErrUnknown // it may be on another disk
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.live, j.gone = false, true
	j.shut()
	s.bytes.Add(-j.all)
	return os.RemoveAll(j.dir)
}

// Old lists those made before a time.
func (s *Store) Old(before time.Time) (l []meta.JournalID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, j := range s.m {
		if j.at.Before(before) {
			l = append(l, id)
		}
	}
	return l
}

// boot is another one each time the machine starts, "" if that isn't known.
var boot = sync.OnceValue(func() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return bootTime()
	}
	return strings.TrimSpace(string(b))
})

// Unpack is the opposite of client.PackJournal.
func Unpack(b []byte) (mtime int64, l []client.Span, err error) {
	bad := errors.New("a change in a journal makes no sense")
	if len(b) < 8 {
		return 0, nil, bad
	}
	mtime = int64(binary.BigEndian.Uint64(b))
	for b = b[8:]; len(b) > 0; {
		if len(b) < 12 {
			return 0, nil, bad
		}
		off, n := int64(binary.BigEndian.Uint64(b)), int(binary.BigEndian.Uint32(b[8:]))
		if b = b[12:]; len(b) < n || off < 0 {
			return 0, nil, bad
		}
		l = append(l, client.Span{Off: off, Data: b[:n:n]})
		b = b[n:]
	}
	return mtime, l, nil
}
