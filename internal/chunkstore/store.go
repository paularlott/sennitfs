package chunkstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/badger/v4"
)

// content is where the chunks' content is kept, the one thing the two kinds do
// differently. The store holds the chunk's lock around each call.
type content interface {
	// read returns the content if it is there and matches the hash, otherwise
	// ErrNotFound or ErrCorrupt.
	read(h Hash) ([]byte, error)
	// write stores content, replacing any. It may use txn, in which its first
	// stamp is stored next, or finish before.
	write(txn *badger.Txn, h Hash, data []byte) error
	// remove deletes content in txn, which also deletes the last stamp, or
	// returns a function to do it once that is committed.
	remove(txn *badger.Txn, h Hash) (after func() error, err error)
	// each calls fn with every stored hash, in order.
	each(fn func(Hash) error) error
	// reclaim gives space back. compact says there were deletes since the last
	// time.
	reclaim(ctx context.Context, compact bool) error
	// salvage looks for older copies of content that Reclaim was moving when the
	// machine stopped, puts them back and calls found.
	salvage(want map[Hash]bool, found func(Hash)) error
}

const stripes = 1024

type store struct {
	id   string
	dir  string
	log  *slog.Logger
	lock *os.File
	db   *badger.DB
	blog *badgerLog
	data content

	// gate is held for reading by every call. Held for writing, nothing else
	// uses the database.
	gate   sync.RWMutex
	closed bool

	// chunks has the lock for each hash, shared by those with equal first bits.
	chunks [stripes]sync.RWMutex

	minFree uint64
	sync    bool
	syncing sync.Mutex
	loop    sync.WaitGroup // the background sync
	faulted atomic.Bool    // see catchFault

	reclaiming sync.Mutex
	stop       context.CancelFunc // ends Reclaim when closing
	stopped    context.Context

	mu      sync.Mutex
	used    uint64
	count   int64
	deleted bool  // something was, since the last Reclaim
	litter  bool  // content without a stamp may have been left behind
	dirty   bool  // something was written since the last background sync
	last    int64 // latest time given out
}

// Open opens the store in dir, making it if the directory is new or empty.
func Open(dir string, o Options) (_ Store, err error) {
	if o.Kind == "" {
		o.Kind = KindBadger
	}
	if o.Kind != KindBadger && o.Kind != KindFiles {
		return nil, fmt.Errorf("chunkstore: unknown kind %q", o.Kind)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.valueLogFileSize == 0 {
		o.valueLogFileSize = defaultValueLogFileSize
	}
	if o.syncEvery == 0 {
		o.syncEvery = syncEvery
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &store{dir: dir, log: o.Logger.With("dir", dir), deleted: true, sync: o.Sync, minFree: o.MinFree}
	s.blog = &badgerLog{Logger: s.log}
	s.stopped, s.stop = context.WithCancel(context.Background())
	defer func() {
		if err != nil {
			s.stop()
			s.loop.Wait()
			if s.db != nil {
				s.closeDB()
			}
			if s.lock != nil {
				s.lock.Close()
			}
		}
	}()
	if s.lock, err = lockDir(dir); err != nil {
		return nil, err
	}
	if s.id, err = diskID(dir, o.Kind); err != nil {
		return nil, err
	}
	if s.minFree == 0 {
		total, _, err := diskSpace(dir)
		if err != nil {
			return nil, err
		}
		s.minFree = min(1<<30, total/50)
	}
	at, state, err := s.readState()
	if err != nil {
		return nil, err
	}
	if o.Kind == KindBadger {
		err = s.openBadger(o)
	} else {
		err = s.openFiles(o)
	}
	if err != nil {
		return nil, fmt.Errorf("chunkstore: opening %s: %w", dir, err)
	}
	if err = s.tidy(); err != nil {
		return nil, fmt.Errorf("chunkstore: checking %s: %w", dir, err)
	}
	if err = s.startSyncing(o, at, state); err != nil {
		return nil, fmt.Errorf("chunkstore: checking %s: %w", dir, err)
	}
	return s, nil
}

func (s *store) ID() string { return s.id }

// enter starts a call, unless the store is closed. Every enter needs a
// gate.RUnlock.
func (s *store) enter() error {
	s.gate.RLock()
	if s.closed {
		s.gate.RUnlock()
		return ErrClosed
	}
	return nil
}

func (s *store) chunk(h Hash) *sync.RWMutex {
	return &s.chunks[binary.BigEndian.Uint16(h[:])%stripes]
}

func (s *store) Put(h Hash, data []byte) (Stamp, error) {
	if len(data) > MaxSize {
		return Stamp{}, ErrTooLarge
	}
	if Sum(data) != h {
		return Stamp{}, ErrMismatch
	}
	if err := s.enter(); err != nil {
		return Stamp{}, err
	}
	defer s.gate.RUnlock()
	l := s.chunk(h)
	l.Lock()
	defer l.Unlock()

	stamp := newStamp()
	hadStamp, err := s.stamped(h, stamp)
	if err != nil {
		return Stamp{}, err
	}
	_, rerr := s.data.read(h)

	txn := s.db.NewTransaction(true)
	defer txn.Discard()
	if rerr != nil {
		if !errors.Is(rerr, ErrNotFound) {
			s.log.Warn("replacing a damaged chunk", "chunk", h, "err", rerr)
		}
		_, free, err := diskSpace(s.dir)
		if err != nil {
			return Stamp{}, err
		}
		if free < s.minFree+uint64(len(data)) {
			return Stamp{}, ErrFull
		}
		if err := s.data.write(txn, h, data); err != nil {
			s.leftBehind()
			return Stamp{}, err
		}
	}
	if err := txn.Set(stampKey(h, stamp), encodeInfo(uint32(len(data)), s.now())); err != nil {
		s.leftBehind()
		return Stamp{}, err
	}
	if err := s.commit(txn); err != nil {
		s.leftBehind()
		return Stamp{}, err
	}
	s.mu.Lock()
	if !hadStamp {
		s.used += uint64(len(data))
		s.count++
	}
	if rerr != nil && !errors.Is(rerr, ErrNotFound) {
		s.deleted = true // the damaged data
	}
	s.mu.Unlock()
	return stamp, nil
}

// commit commits, and fails if a sync has failed, which Badger may only log.
// What is on the disk is unknown after that, so later writes fail as well.
func (s *store) commit(txn *badger.Txn) error {
	if err := txn.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
	if s.blog.syncFailed.Load() {
		return errSyncFailed
	}
	return nil
}

func (s *store) leftBehind() {
	s.mu.Lock()
	s.litter = true
	s.mu.Unlock()
}

// stamped reports whether h has a stamp other than except.
func (s *store) stamped(h Hash, except Stamp) (found bool, err error) {
	err = s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{Prefix: hashKey(stampPrefix, h)})
		defer it.Close()
		for it.Rewind(); it.Valid() && !found; it.Next() {
			found = !bytes.Equal(it.Item().Key()[dataKeyLen:], except[:])
		}
		return nil
	})
	return found, err
}

func (s *store) Get(h Hash) ([]byte, error) {
	if err := s.enter(); err != nil {
		return nil, err
	}
	defer s.gate.RUnlock()
	l := s.chunk(h)
	l.RLock()
	defer l.RUnlock()
	return s.data.read(h)
}

func (s *store) Has(h Hash, st Stamp) (bool, error) {
	if err := s.enter(); err != nil {
		return false, err
	}
	defer s.gate.RUnlock()
	return s.has(h, st)
}

func (s *store) has(h Hash, st Stamp) (bool, error) {
	err := s.db.View(func(txn *badger.Txn) error {
		_, err := txn.Get(stampKey(h, st))
		return err
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *store) Delete(h Hash, st Stamp) error {
	if err := s.enter(); err != nil {
		return err
	}
	defer s.gate.RUnlock()
	l := s.chunk(h)
	l.Lock()
	defer l.Unlock()

	txn := s.db.NewTransaction(true)
	defer txn.Discard()
	item, err := txn.Get(stampKey(h, st))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	in, err := decodeInfo(item)
	if err != nil {
		return err
	}
	others, err := s.stamped(h, st)
	if err != nil {
		return err
	}
	if err := txn.Delete(stampKey(h, st)); err != nil {
		return err
	}
	if others {
		return s.commit(txn)
	}
	after, err := s.data.remove(txn, h)
	if err != nil {
		return err
	}
	if err := s.commit(txn); err != nil {
		return err
	}
	s.mu.Lock()
	s.used -= uint64(in.Size)
	s.count--
	s.deleted = true
	s.mu.Unlock()
	if after != nil {
		if err := after(); err != nil {
			// The stamp is gone, which is what was asked. Reclaim tries again.
			s.log.Warn("couldn't remove a deleted chunk", "chunk", h, "err", err)
			s.leftBehind()
		}
	}
	return nil
}

func (s *store) List(after Hash, max int) ([]Info, error) {
	if err := s.enter(); err != nil {
		return nil, err
	}
	defer s.gate.RUnlock()
	if max < 1 {
		max = 1
	}
	var out []Info
	err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte{stampPrefix}})
		defer it.Close()
		// The longest possible key of this hash and one byte more.
		from := append(hashKey(stampPrefix, after), bytes.Repeat([]byte{0xff}, stampLen+1)...)
		for it.Seek(from); it.Valid(); it.Next() {
			in, err := decodeInfo(it.Item())
			if err != nil {
				return err
			}
			if len(out) >= max && in.Hash != out[len(out)-1].Hash {
				break
			}
			out = append(out, in)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *store) Usage() (Usage, error) {
	if err := s.enter(); err != nil {
		return Usage{}, err
	}
	defer s.gate.RUnlock()
	total, free, err := diskSpace(s.dir)
	if err != nil {
		return Usage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return Usage{Total: total, Free: free - min(free, s.minFree), Used: s.used, Chunks: s.count}, nil
}

func (s *store) Reclaim(ctx context.Context) error {
	s.reclaiming.Lock()
	defer s.reclaiming.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.stopped, cancel)()

	s.gate.RLock()
	closed := s.closed
	s.gate.RUnlock()
	if closed {
		return ErrClosed
	}
	if s.faulted.Load() {
		return errFaulted
	}

	s.mu.Lock()
	deleted, litter := s.deleted, s.litter
	s.deleted, s.litter = false, false
	s.mu.Unlock()
	err := s.reclaim(ctx, deleted, litter)
	if err != nil {
		s.mu.Lock()
		s.deleted = s.deleted || deleted
		s.litter = s.litter || litter
		s.mu.Unlock()
		if s.stopped.Err() != nil {
			return ErrClosed
		}
	}
	return err
}

func (s *store) reclaim(ctx context.Context, deleted, litter bool) error {
	if litter {
		if err := s.sweep(ctx); err != nil {
			return err
		}
	}
	return s.data.reclaim(ctx, deleted)
}

// Close waits for calls in progress. A Reclaim stops at its next step.
func (s *store) Close() error {
	s.stop()
	s.loop.Wait()
	s.reclaiming.Lock()
	defer s.reclaiming.Unlock()
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if err := s.closeDB(); err != nil {
		return err // still locked: Badger may not be done
	}
	err := s.lastSync()
	return errors.Join(err, s.lock.Close())
}

func (s *store) lastSync() error {
	if s.blog.syncFailed.Load() {
		return errSyncFailed // and the next Open checks what is there
	}
	if err := syncDisk(s.dir); err != nil {
		return err
	}
	return s.writeState(s.now(), stateClean)
}

// closeDB closes Badger. After a fault that never ends, see catchFault.
func (s *store) closeDB() error {
	if !s.faulted.Load() {
		return s.db.Close()
	}
	done := make(chan error, 1)
	go func() { done <- s.db.Close() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		return errFaulted
	}
}

var errFaulted = errors.New("chunkstore: reading the disk failed, and the store is stuck until the process restarts")

// survey compares the content with the stamps.
func (s *store) survey() (orphans []Hash, missing []Info, used uint64, count int64, err error) {
	err = s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte{stampPrefix}})
		defer it.Close()
		it.Rewind()
		// stamps takes all of the next hash's, up to limit.
		stamps := func(limit *Hash) (ins []Info, err error) {
			for ; it.Valid(); it.Next() {
				in, err := decodeInfo(it.Item())
				if err != nil {
					return nil, err
				}
				if limit != nil && bytes.Compare(in.Hash[:], limit[:]) > 0 || len(ins) > 0 && in.Hash != ins[0].Hash {
					break
				}
				ins = append(ins, in)
			}
			return ins, nil
		}
		err := s.data.each(func(h Hash) error {
			for {
				ins, err := stamps(&h)
				if err != nil {
					return err
				}
				if len(ins) == 0 {
					orphans = append(orphans, h)
					return nil
				}
				if ins[0].Hash == h {
					used += uint64(ins[0].Size)
					count++
					return nil
				}
				missing = append(missing, ins...)
			}
		})
		if err != nil {
			return err
		}
		for {
			ins, err := stamps(nil)
			if err != nil || len(ins) == 0 {
				return err
			}
			missing = append(missing, ins...)
		}
	})
	return
}

// tidy puts right what a crash left when opening: content without a stamp goes,
// and so do stamps without content, which only a power failure can leave. The
// master then sees that those copies are gone and has them made again.
func (s *store) tidy() error {
	orphans, missing, used, count, err := s.survey()
	if err != nil {
		return err
	}
	s.used, s.count = used, count
	if len(missing) > 0 {
		s.log.Error("chunks are missing, probably lost in a power failure", "stamps", len(missing))
		wb := s.db.NewWriteBatch()
		defer wb.Cancel()
		for _, in := range missing {
			if err := wb.Delete(stampKey(in.Hash, in.Stamp)); err != nil {
				return err
			}
		}
		if err := wb.Flush(); err != nil {
			return err
		}
	}
	for _, h := range orphans {
		if err := s.removeOrphan(h); err != nil {
			return err
		}
	}
	if len(orphans) > 0 {
		s.log.Info("removed content without a stamp", "chunks", len(orphans))
	}
	return nil
}

// sweep removes content without a stamp while the store is in use.
func (s *store) sweep(ctx context.Context) error {
	if err := s.enter(); err != nil {
		return err
	}
	defer s.gate.RUnlock()
	orphans, _, _, _, err := s.survey()
	if err != nil {
		return err
	}
	for _, h := range orphans {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.removeOrphan(h); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) removeOrphan(h Hash) error {
	l := s.chunk(h)
	l.Lock()
	defer l.Unlock()
	// It may have been stored since the survey.
	if found, err := s.stamped(h, Stamp{}); err != nil || found {
		return err
	}
	txn := s.db.NewTransaction(true)
	defer txn.Discard()
	after, err := s.data.remove(txn, h)
	if err != nil {
		return err
	}
	if err := s.commit(txn); err != nil {
		return err
	}
	if after != nil {
		return after()
	}
	return nil
}

func makeDir(dir string, sync bool) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if sync {
		return syncDir(filepath.Dir(dir))
	}
	return nil
}
