package meta

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/room"
	"github.com/paularlott/sennitfs/internal/version"
)

// State is the masters' state, in Pebble. It implements mlog.StateMachine.
//
// Pebble's own log is off, as the masters have one. New changes are in memory
// and go to disk now and then, sorted, all up to some entry. After a crash the
// state is as it was then, whole, and the entries since are applied again. The
// log is only shortened after Sync, which writes everything out.
type State struct {
	dir   string
	cache int64
	log   *slog.Logger

	reserve *room.Reserve

	use sync.RWMutex // held for reading while db is used, for writing to replace it
	db  *pebble.DB
	// files are db's, which waits when it finds no room for them.
	files *room.FS

	mu sync.RWMutex // held for writing by Apply
	at mlog.Position

	// Only for who may call Apply:
	ahead  *worked // by WorkAhead, nil if nothing
	recent recent

	keys atomic.Pointer[Keys]

	// OnChange, if set, is told what is about to change of what gateways may
	// have in memory.
	OnChange func([]Touched)
	// OnShort, if set, is told of chunks that were just used and lack copies
	// beyond those a write waits for. It must not block.
	OnShort func([]Short)
}

var (
	kApplied = key(kInfo, []byte("applied"))
	// kSet has who the masters are, for the log: a position and then its data.
	kSet = key(kInfo, []byte("set"))
)

// Open opens the state in a folder. Below it is one folder for the database in
// use, named in the file CURRENT. cache is how many bytes of memory to use for
// what is read, 0 for 256 MiB.
func Open(dir string, cache int64, log *slog.Logger) (*State, error) {
	return OpenWith(dir, cache, nil, log)
}

// OpenWith is Open with a reserve, to let go of when there is no room.
func OpenWith(dir string, cache int64, reserve *room.Reserve, log *slog.Logger) (*State, error) {
	if cache <= 0 {
		cache = 256 << 20
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &State{dir: dir, cache: cache, reserve: reserve, log: log}
	cur, err := os.ReadFile(filepath.Join(dir, "CURRENT"))
	if errors.Is(err, os.ErrNotExist) {
		cur = []byte("state-1")
		if err = s.setCurrent(string(cur)); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	// What a copy that was cut short left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "state-") && e.Name() != string(cur) {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	if s.db, s.files, err = s.openDB(filepath.Join(dir, string(cur))); err != nil {
		return nil, err
	}
	if s.at, err = readApplied(s.db); err == nil {
		err = s.readKeys(s.db)
	}
	if err == nil {
		err = s.View(func(v *View) error {
			if v.t.info.Carried > 0 {
				return errCarried
			}
			if l := v.t.info.Level; l > version.Level() {
				return tooOld(l)
			}
			return nil
		})
	}
	if err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

// errCarried is for a state or a log with files' content in it. Going on would
// lose that.
var errCarried = errors.New("this master was stopped while it still had small changes of files that weren't on chunk servers yet: start the version of before once more, let nobody write for 10 seconds, and stop it then")

func (s *State) setCurrent(name string) error {
	tmp := filepath.Join(s.dir, "CURRENT.new")
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.WriteString(name)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(s.dir, "CURRENT"))
	}
	if err != nil {
		return err
	}
	return SyncDir(s.dir)
}

// SyncDir makes the names in a folder durable.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (s *State) openDB(dir string) (*pebble.DB, *room.FS, error) {
	if free, err := room.Free(s.dir); err == nil && free < 1<<20 && !s.reserve.Release() {
		return nil, nil, fmt.Errorf("%w: opening %s takes a little more than the %d KiB left", mlog.ErrNoRoom, s.dir, free>>10)
	}
	files := room.NewFS(vfs.Default, dir, s.reserve, s.log)
	o := &pebble.Options{
		FS:                          files,
		DisableWAL:                  true,
		FormatMajorVersion:          pebble.FormatNewest,
		CacheSize:                   s.cache,
		MemTableSize:                64 << 20,
		MemTableStopWritesThreshold: 6,
		L0CompactionThreshold:       4,
		LBaseMaxBytes:               256 << 20,
		CompactionConcurrencyRange:  func() (int, int) { return 1, 3 },
		BytesPerSync:                1 << 20,
		Logger:                      pebbleLog{s.log},
	}
	for i := range o.Levels {
		o.Levels[i].FilterPolicy = bloom.FilterPolicy(10)
		o.Levels[i].FilterType = pebble.TableFilter
		o.Levels[i].BlockSize = 16 << 10
		o.Levels[i].Compression = func() *sstable.CompressionProfile { return sstable.SnappyCompression }
	}
	db, err := pebble.Open(dir, o)
	return db, files, err
}

// pebbleLog passes Pebble's errors on.
type pebbleLog struct{ l *slog.Logger }

func (pebbleLog) Infof(string, ...any) {}
func (p pebbleLog) Errorf(f string, a ...any) {
	p.l.Error("pebble: " + strings.TrimSpace(fmt.Sprintf(f, a...)))
}
func (p pebbleLog) Fatalf(f string, a ...any) {
	p.Errorf(f, a...)
	panic("pebble: " + fmt.Sprintf(f, a...))
}

func readApplied(db pebble.Reader) (p mlog.Position, err error) {
	v, c, err := db.Get(kApplied)
	if errors.Is(err, pebble.ErrNotFound) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	defer c.Close()
	return mlog.Position{Epoch: be8u(v), Index: be8u(v[8:])}, nil
}

// Close writes everything out first, so that opening is quick.
func (s *State) Close() error {
	s.use.Lock()
	defer s.use.Unlock()
	s.ahead.drop()
	s.ahead = nil
	err := s.files.Do(func() error { return errors.Join(s.db.Flush(), s.db.Close()) })
	if errors.Is(err, room.ErrNone) {
		// The log has all that is missing, as Sync never said otherwise.
		s.log.Warn("the state couldn't be written, as the disk is full", "in", s.dir)
		return nil
	}
	return err
}

func (s *State) Applied() mlog.Position {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.at
}

// Set is for the log: see mlog.StateMachine.
func (s *State) Set() (at mlog.Position, data []byte, err error) {
	s.use.RLock()
	defer s.use.RUnlock()
	return s.set()
}

func (s *State) set() (at mlog.Position, data []byte, err error) {
	v, c, err := s.db.Get(kSet)
	if errors.Is(err, pebble.ErrNotFound) {
		return at, nil, nil
	} else if err != nil {
		return at, nil, err
	}
	defer c.Close()
	return mlog.Position{Epoch: be8u(v), Index: be8u(v[8:])}, bytes.Clone(v[16:]), nil
}

// Sync returns once everything applied before is on the disk.
func (s *State) Sync() error {
	s.use.RLock()
	defer s.use.RUnlock()
	if err := s.files.Do(s.db.Flush); errors.Is(err, room.ErrNone) {
		return mlog.ErrNoRoom
	} else {
		return err
	}
}

// Short is a chunk that lacks copies, and whose session used it just now.
type Short struct {
	Hash    Hash
	Session uint64
}

// Apply applies entries, all together with the position they reach.
func (s *State) Apply(entries []mlog.Entry) ([]any, error) {
	s.use.RLock()
	defer s.use.RUnlock()
	w := s.ahead
	s.ahead = nil
	if w == nil || !w.of(s.at, entries) {
		w.drop()
		var err error
		if w, err = s.work(entries); err != nil {
			return nil, err
		}
	}
	defer w.drop()
	s.mu.Lock() // at changes with the data
	defer s.mu.Unlock()
	if s.OnChange != nil {
		s.OnChange(w.touched)
	}
	if err := s.db.Apply(w.b, pebble.NoSync); err != nil {
		return nil, err
	}
	s.recent.applied(w.changed)
	last := entries[len(entries)-1]
	s.at = mlog.Position{Epoch: last.Epoch, Index: last.Index}
	if w.newKeys {
		if err := s.readKeys(s.db); err != nil {
			return nil, err
		}
	}
	if s.OnShort != nil && len(w.short) > 0 {
		s.OnShort(w.short)
	}
	return w.res, nil
}

// WorkAhead works out what entries change that may never count, so that Apply
// has less to do if it gets just these next. Until then nobody sees any of it,
// and what isn't wanted after all is forgotten.
func (s *State) WorkAhead(entries []mlog.Entry) error {
	s.use.RLock()
	defer s.use.RUnlock()
	s.ahead.drop()
	var err error
	s.ahead, err = s.work(entries)
	return err
}

// worked is what entries change, not yet in the state.
type worked struct {
	after   mlog.Position // the state they were worked out from
	entries []mlog.Position
	b       *pebble.Batch
	res     []any
	touched []Touched
	short   []Short
	newKeys bool
	changed map[string][]byte // for recent
}

// of says whether it is of these entries, on top of that state. Entries with the
// same position are the same: see package mlog.
func (w *worked) of(after mlog.Position, entries []mlog.Entry) bool {
	return w.after == after && slices.EqualFunc(w.entries, entries, func(p mlog.Position, e mlog.Entry) bool {
		return p.Index == e.Index && p.Epoch == e.Epoch
	})
}

func (w *worked) drop() {
	if w != nil {
		w.b.Close()
	}
}

// work changes nothing but the batch it returns.
func (s *State) work(entries []mlog.Entry) (_ *worked, err error) {
	b := s.db.NewIndexedBatch()
	w := &worked{after: s.at, b: b, changed: map[string][]byte{}}
	defer func() {
		if p := recover(); p != nil {
			se, ok := p.(storeError)
			if !ok {
				panic(p)
			}
			err = se.err
		}
		if err != nil {
			b.Close()
		}
	}()
	for _, e := range entries {
		w.entries = append(w.entries, mlog.Position{Epoch: e.Epoch, Index: e.Index})
		var rep *Reply
		if e.Set {
			if err := b.Set(kSet, slices.Concat(be8(e.Epoch), be8(e.Index), e.Data), nil); err != nil {
				return nil, err
			}
		} else if len(e.Data) > 0 {
			var c Command
			if err := Decode(e.Data, &c); err != nil {
				return nil, fmt.Errorf("entry %d: %w", e.Index, err)
			}
			t := &tx{b: b, dirty: map[string][]byte{}, index: e.Index, recent: &s.recent, before: w.changed}
			rep = t.run(&c)
			if err := t.flush(b); err != nil {
				return nil, err
			}
			if !t.again {
				rep.Index = e.Index
			}
			x := Touched{Index: e.Index, bucket: t.where}
			if t.wide {
				x.bucket = 0
			}
			if rep.Err == nil {
				for _, h := range t.short {
					w.short = append(w.short, Short{h, c.Session})
				}
				for _, k := range t.held {
					rep.Changes = append(rep.Changes, Change{Key: k})
					x.Keys = append(x.Keys, k)
				}
			}
			for _, k := range t.order {
				w.newKeys = w.newKeys || k[0] == kKey || k[0] == kUser // whom tokens follow
				if watched(k) && !t.filling {
					rep.Changes = append(rep.Changes, Change{[]byte(k), t.dirty[k]})
					x.Keys = append(x.Keys, []byte(k))
				}
			}
			if len(x.Keys) > 0 {
				w.touched = append(w.touched, x)
			}
			if rep.Err == nil && !t.again && t.rights {
				// What gateways have in memory they may have no right to now.
				w.touched = append(w.touched, Touched{Index: e.Index, All: true, Keyed: true})
			}
		}
		w.res = append(w.res, rep)
	}
	last := entries[len(entries)-1]
	if err := b.Set(kApplied, append(be8(last.Epoch), be8(last.Index)...), nil); err != nil {
		return nil, err
	}
	return w, nil
}

const snapMagic = "sennit-state-1\n"

// Snapshot writes the whole state: a header, then each key and value, then the
// checksum of it all. Changes go on meanwhile and aren't in it.
func (s *State) Snapshot(w io.Writer) error {
	h := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(w, h), 1<<16)
	if _, err := s.each(func(at mlog.Position) error {
		bw.WriteString(snapMagic)
		_, err := bw.Write(append(be8(at.Epoch), be8(at.Index)...))
		return err
	}, func(k, v []byte) error {
		bw.Write(lengths(k, v))
		bw.Write(k)
		_, err := bw.Write(v)
		return err
	}); err != nil {
		return err
	}
	bw.Write(make([]byte, 8))
	if err := bw.Flush(); err != nil {
		return err
	}
	_, err := w.Write(h.Sum(nil))
	return err
}

func lengths(k, v []byte) []byte {
	n := binary.BigEndian.AppendUint32(nil, uint32(len(k)))
	return binary.BigEndian.AppendUint32(n, uint32(len(v)))
}

// each goes through the whole state as it is now.
func (s *State) each(begin func(mlog.Position) error, fn func(k, v []byte) error) (at mlog.Position, err error) {
	s.use.RLock()
	defer s.use.RUnlock()
	b := s.db.NewSnapshot()
	defer b.Close()
	if at, err = readApplied(b); err != nil {
		return at, err
	}
	if err := begin(at); err != nil {
		return at, err
	}
	it, err := b.NewIter(nil)
	if err != nil {
		return at, err
	}
	for ok := it.First(); ok; ok = it.Next() {
		v, err := it.ValueAndErr()
		if err == nil {
			err = fn(it.Key(), v)
		}
		if err != nil {
			return at, errors.Join(err, it.Close())
		}
	}
	return at, it.Close()
}

type hashReader struct {
	r io.Reader
	h hash.Hash
}

func (r hashReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.h.Write(p[:n])
	return n, err
}

// Restore replaces the state with a snapshot, if that is newer. The old state
// is used until the new one is complete, checked and on disk.
func (s *State) Restore(r io.Reader) error {
	br := bufio.NewReaderSize(r, 1<<16)
	hr := hashReader{br, sha256.New()}
	head := make([]byte, len(snapMagic)+16)
	if _, err := io.ReadFull(hr, head); err != nil {
		return err
	}
	if string(head[:len(snapMagic)]) != snapMagic {
		return errors.New("not a snapshot")
	}
	at := mlog.Position{Epoch: be8u(head[len(snapMagic):]), Index: be8u(head[len(snapMagic)+8:])}
	if at.Index <= s.Applied().Index {
		return nil
	}
	name := fmt.Sprintf("state-%d-%d", at.Epoch, at.Index)
	dir := filepath.Join(s.dir, name)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	// It would wait for room half way, with nothing here to make any.
	if free, err := room.Free(s.dir); err != nil {
		return err
	} else if n := s.db.Metrics().DiskSpaceUsage(); free < n+n/4+64<<20 {
		return fmt.Errorf("%w for a copy of the state: %d MiB are free, and this one's takes %d MiB", mlog.ErrNoRoom, free>>20, n>>20)
	}
	db, files, err := s.openDB(dir)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			db.Close()
			os.RemoveAll(dir)
		}
	}()
	wb := db.NewBatch()
	write := func() error {
		err := errors.Join(db.Apply(wb, pebble.NoSync), wb.Close())
		wb = db.NewBatch()
		return err
	}
	for {
		var n [8]byte
		if _, err := io.ReadFull(hr, n[:]); err != nil {
			return err
		}
		kl, vl := binary.BigEndian.Uint32(n[:]), binary.BigEndian.Uint32(n[4:])
		if kl == 0 {
			break
		}
		if kl > 1<<16 || vl > 64<<20 {
			return errors.New("damaged snapshot")
		}
		kv := make([]byte, kl+vl)
		if _, err := io.ReadFull(hr, kv); err != nil {
			return err
		}
		if err := wb.Set(kv[:kl:kl], kv[kl:], nil); err != nil {
			return err
		}
		if wb.Len() > 4<<20 {
			if err := write(); err != nil {
				return err
			}
		}
	}
	want := hr.h.Sum(nil)
	sum := make([]byte, len(want))
	if _, err := io.ReadFull(br, sum); err != nil {
		return err
	}
	if string(sum) != string(want) {
		return errors.New("damaged snapshot: checksum")
	}
	if err := write(); err != nil {
		return err
	}
	if got, err := readApplied(db); err != nil || got != at {
		return fmt.Errorf("snapshot says %v but holds %v: %v", at, got, err)
	}
	if err := db.Flush(); err != nil {
		return err
	}
	if err := SyncDir(dir); err != nil {
		return err
	}
	s.use.Lock()
	defer s.use.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := os.ReadFile(filepath.Join(s.dir, "CURRENT"))
	if err != nil {
		return err
	}
	if err := s.setCurrent(name); err != nil {
		return err
	}
	s.ahead.drop()
	s.ahead, s.recent = nil, recent{}
	old := s.db
	s.db, s.files, s.at, ok = db, files, at, true
	if err := s.readKeys(db); err != nil {
		return err
	}
	oldDir := filepath.Join(s.dir, string(cur))
	if err := old.Close(); err != nil {
		s.log.Warn("closing the old state", "error", err)
	}
	return os.RemoveAll(oldDir)
}

// Digest is a hash of the whole state, equal on masters that are at the same
// position.
func (s *State) Digest() (at mlog.Position, sum string, err error) {
	h := sha256.New()
	at, err = s.each(func(mlog.Position) error { return nil }, func(k, v []byte) error {
		h.Write(lengths(k, v))
		h.Write(k)
		_, err := h.Write(v)
		return err
	})
	return at, fmt.Sprintf("%x", h.Sum(nil)), err
}
