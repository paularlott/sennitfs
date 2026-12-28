// Package logstore keeps a master's log and its promises in Badger.
package logstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"syscall"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/dgraph-io/badger/v4/options"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/mlog"
)

// Keys: "h" the hard state, "b" generation and base, "w"+name a witness,
// "e"+generation+index an entry (epoch, then data). Starting the log anew only
// changes the generation, so it is one small write whatever the log's length.
var (
	kHard = []byte("h")
	kBase = []byte("b")
)

// run is a stretch of entries of one epoch, from index first on.
type run struct{ first, epoch uint64 }

type Store struct {
	db      *badger.DB
	log     *slog.Logger
	dir     string
	minFree uint64

	mu   sync.RWMutex
	gen  uint64
	base mlog.Position
	last mlog.Position
	runs []run // of the entries after base
	wit  map[string]mlog.Witness

	checked time.Time // when free space was last looked at
	full    error
}

type Options struct {
	Sync   bool // each write waits for the disk
	Logger *slog.Logger
	// MinFree is the space below which writing is refused (256 MiB). Badger
	// ends the process when a disk is really full.
	MinFree uint64
}

func Open(dir string, o Options) (*Store, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.MinFree == 0 {
		o.MinFree = 256 << 20
	}
	if err := chunkstore.RemoveEmpty(dir); err != nil {
		return nil, err
	}
	db, err := badger.Open(badger.DefaultOptions(dir).WithSyncWrites(o.Sync).WithLogger(meta.BadgerLogger(o.Logger)).
		WithCompression(options.None).WithBlockCacheSize(16 << 20).WithIndexCacheSize(8 << 20).
		WithMemTableSize(64 << 20).WithNumMemtables(2).WithNumCompactors(2).WithDetectConflicts(false).
		WithValueThreshold(1 << 20).WithValueLogFileSize(64 << 20).WithMetricsEnabled(false))
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, log: o.Logger, dir: dir, minFree: o.MinFree, wit: map[string]mlog.Witness{}}
	if err := s.load(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func u64(b []byte) uint64 { return binary.BigEndian.Uint64(b) }
func put(b []byte, v ...uint64) []byte {
	for _, x := range v {
		b = binary.BigEndian.AppendUint64(b, x)
	}
	return b
}
func (s *Store) key(index uint64) []byte { return put([]byte("e"), s.gen, index) }

func (s *Store) load() error {
	var stale [][]byte
	err := s.db.View(func(t *badger.Txn) error {
		if v, err := get(t, kBase); err != nil {
			return err
		} else if v != nil {
			s.gen, s.base = u64(v), mlog.Position{Epoch: u64(v[8:]), Index: u64(v[16:])}
		}
		s.last = s.base
		it := t.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek([]byte("w")); it.ValidForPrefix([]byte("w")); it.Next() {
			v, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			s.wit[string(it.Item().Key()[1:])] = mlog.Witness{Promised: u64(v), Last: mlog.Position{Epoch: u64(v[8:]), Index: u64(v[16:])}}
		}
		for it.Seek([]byte("e")); it.ValidForPrefix([]byte("e")); it.Next() {
			k := it.Item().KeyCopy(nil)
			gen, index := u64(k[1:]), u64(k[9:])
			if gen != s.gen || index <= s.base.Index {
				stale = append(stale, k)
				continue
			}
			if index != s.last.Index+1 {
				return fmt.Errorf("the log has entry %d after %d", index, s.last.Index)
			}
			if err := it.Item().Value(func(v []byte) error { s.extend(index, u64(v)); return nil }); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.drop(stale)
}

func get(t *badger.Txn, k []byte) ([]byte, error) {
	it, err := t.Get(k)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return it.ValueCopy(nil)
}

// drop removes keys nothing refers to. Being cut short does no harm: Open does
// the rest.
func (s *Store) drop(keys [][]byte) error {
	if len(keys) == 0 {
		return nil
	}
	wb := s.db.NewWriteBatch()
	defer wb.Cancel()
	for _, k := range keys {
		if err := wb.Delete(k); err != nil {
			return err
		}
	}
	return wb.Flush()
}

func (s *Store) extend(index, epoch uint64) {
	if len(s.runs) == 0 || s.runs[len(s.runs)-1].epoch != epoch {
		s.runs = append(s.runs, run{index, epoch})
	}
	s.last = mlog.Position{Epoch: epoch, Index: index}
}

// room refuses writing on a disk that is nearly full. mu is held.
func (s *Store) room() error {
	if time.Since(s.checked) > 2*time.Second {
		s.checked = time.Now()
		var st syscall.Statfs_t
		s.full = nil
		if err := syscall.Statfs(s.dir, &st); err == nil && uint64(st.Bavail)*uint64(st.Bsize) < s.minFree {
			s.full = fmt.Errorf("less than %d MiB free in %s", s.minFree>>20, s.dir)
		}
	}
	return s.full
}

func (s *Store) Load() (hs mlog.HardState, exists bool, err error) {
	err = s.db.View(func(t *badger.Txn) error {
		v, err := get(t, kHard)
		if err == nil && v != nil {
			hs, exists = mlog.HardState{Promised: u64(v), Recovering: v[8] == 1}, true
		}
		return err
	})
	return hs, exists, err
}

func (s *Store) set(k, v []byte) error {
	return s.db.Update(func(t *badger.Txn) error { return t.Set(k, v) })
}

func (s *Store) SaveHard(h mlog.HardState) error {
	v := append(put(nil, h.Promised), 0)
	if h.Recovering {
		v[8] = 1
	}
	return s.set(kHard, v)
}

func (s *Store) Append(entries []mlog.Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.room(); err != nil {
		return err
	}
	first := entries[0].Index
	if first <= s.base.Index || first > s.last.Index+1 {
		return fmt.Errorf("entry %d doesn't fit a log from %v to %v", first, s.base, s.last)
	}
	err := s.db.Update(func(t *badger.Txn) error {
		for i := first + uint64(len(entries)); i <= s.last.Index; i++ {
			if err := t.Delete(s.key(i)); err != nil {
				return err
			}
		}
		for i, e := range entries {
			if e.Index != first+uint64(i) {
				return fmt.Errorf("entry %d is out of order", e.Index)
			}
			if err := t.Set(s.key(e.Index), append(put(make([]byte, 0, 8+len(e.Data)), e.Epoch), e.Data...)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for len(s.runs) > 0 && s.runs[len(s.runs)-1].first >= first {
		s.runs = s.runs[:len(s.runs)-1]
	}
	for _, e := range entries {
		s.extend(e.Index, e.Epoch)
	}
	return nil
}

func (s *Store) Read(index uint64, maxBytes int) (out []mlog.Entry, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if index <= s.base.Index || index > s.last.Index {
		return nil, nil
	}
	err = s.db.View(func(t *badger.Txn) error {
		for size := 0; index <= s.last.Index && (len(out) == 0 || size < maxBytes); index++ {
			v, err := get(t, s.key(index))
			if err != nil {
				return err
			}
			if v == nil {
				return fmt.Errorf("entry %d is missing", index)
			}
			e := mlog.Entry{Index: index, Epoch: u64(v)}
			if len(v) > 8 {
				e.Data = v[8:]
			}
			if size += len(v); size > maxBytes && len(out) > 0 {
				break
			}
			out = append(out, e)
		}
		return nil
	})
	return out, err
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
func (s *Store) Base() mlog.Position { s.mu.RLock(); defer s.mu.RUnlock(); return s.base }

func (s *Store) Compact(index uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index <= s.base.Index {
		return nil
	}
	epoch, ok := s.epochAt(index)
	if !ok {
		return fmt.Errorf("compacting to %d, beyond %v", index, s.last)
	}
	if err := s.set(kBase, put(nil, s.gen, epoch, index)); err != nil {
		return err
	}
	keys := make([][]byte, 0, index-s.base.Index)
	for i := s.base.Index + 1; i <= index; i++ {
		keys = append(keys, s.key(i))
	}
	s.base = mlog.Position{Epoch: epoch, Index: index}
	for len(s.runs) > 1 && s.runs[1].first <= index+1 {
		s.runs = s.runs[1:]
	}
	if s.last.Index == index {
		s.runs = nil
	}
	return s.drop(keys)
}

func (s *Store) Reset(base mlog.Position) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.set(kBase, put(nil, s.gen+1, base.Epoch, base.Index)); err != nil {
		return err
	}
	var keys [][]byte
	for i := s.base.Index + 1; i <= s.last.Index; i++ {
		keys = append(keys, s.key(i))
	}
	s.gen++
	s.base, s.last, s.runs = base, base, nil
	return s.drop(keys)
}

func (s *Store) SaveWitness(peer string, w mlog.Witness) error {
	if err := s.set(append([]byte("w"), peer...), put(nil, w.Promised, w.Last.Epoch, w.Last.Index)); err != nil {
		return err
	}
	s.mu.Lock()
	s.wit[peer] = w
	s.mu.Unlock()
	return nil
}

func (s *Store) Witness(peer string) (mlog.Witness, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	w, ok := s.wit[peer]
	return w, ok
}
