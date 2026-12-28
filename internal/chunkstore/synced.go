package chunkstore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
)

// With Sync off the operating system writes to the disk when it likes, in any
// order. After a power failure a stamp can be there while its content isn't.
//
// So every few seconds everything is synced, and the time it covers is saved.
// When opening after a crash, all chunks stored since are read and checked, and
// what isn't intact is dropped, before anyone can ask for it.
//
// The file SYNCED has the time and one of these:
const (
	stateOpen  = "open"  // in use, Sync off: anything newer has to be checked
	stateSync  = "sync"  // in use, Sync on: each write was synced
	stateClean = "clean" // closed

	stateName = "SYNCED"

	// movingName lists the files that Reclaim is emptying and the chunks in them.
	// Those are older, but their content is in a new place that may not have been
	// synced either.
	movingName = "MOVING"
)

const (
	syncEvery = 10 * time.Second
	// syncMargin is taken off the saved time. None should be needed.
	syncMargin = 5 * time.Second
)

func (s *store) readState() (at int64, state string, err error) {
	b, err := os.ReadFile(filepath.Join(s.dir, stateName))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, stateOpen, nil
	}
	if err != nil {
		return 0, "", err
	}
	f := strings.Fields(string(b))
	if len(f) == 2 {
		if at, err = strconv.ParseInt(f[0], 10, 64); err == nil {
			return at, f[1], nil
		}
	}
	return 0, stateOpen, nil // unreadable: check everything
}

func (s *store) writeState(at int64, state string) error {
	path := filepath.Join(s.dir, stateName)
	if err := writeFile(path+".new", path, fmt.Appendf(nil, "%d %s\n", at, state), true); err != nil {
		return err
	}
	return syncDir(s.dir)
}

// now is the time for StoredAt. It never goes back, not even past a restart, so
// that comparing it with the saved time means something.
func (s *store) now() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = max(s.last, time.Now().UnixMilli())
	return s.last
}

// syncAll makes everything written so far safe, and says so in SYNCED.
func (s *store) syncAll(state string) error {
	s.syncing.Lock()
	defer s.syncing.Unlock()
	if s.blog.syncFailed.Load() {
		return errSyncFailed
	}
	// With the gate closed no Put is between taking its time and committing.
	s.gate.Lock()
	at := s.now()
	s.gate.Unlock()
	err := syncDisk(s.dir)
	if err == nil {
		err = s.writeState(at, state)
	}
	if err != nil {
		// The kernel may forget what it couldn't write, and the next sync would
		// succeed without it. So there is no next one.
		s.blog.syncFailed.Store(true)
		return fmt.Errorf("%w: %w", errSyncFailed, err)
	}
	return nil
}

var errSyncFailed = errors.New("chunkstore: syncing to disk failed, the store no longer takes writes")

func (s *store) syncLoop(every time.Duration) {
	defer s.loop.Done()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.stopped.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		dirty := s.dirty
		s.dirty = false
		s.mu.Unlock()
		if !dirty {
			continue
		}
		if err := s.syncAll(stateOpen); err != nil {
			s.log.Error("background sync failed", "err", err)
			return
		}
	}
}

// checkRecent reads the chunks that may not have reached the disk and drops
// those that aren't intact.
func (s *store) checkRecent(since int64) error {
	moving, _, err := s.readMoving()
	if err != nil {
		return err
	}
	suspect := map[Hash]bool{}
	for h := range moving {
		suspect[h] = true
	}
	err = s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte{stampPrefix}})
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			in, err := decodeInfo(it.Item())
			if err != nil {
				return err
			}
			if in.StoredAt >= since-syncMargin.Milliseconds() {
				suspect[in.Hash] = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	var mu sync.Mutex
	bad := map[Hash]bool{}
	var firstErr error
	work := make(chan Hash)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for h := range work {
				_, err := s.data.read(h)
				mu.Lock()
				switch {
				case errors.Is(err, ErrCorrupt):
					bad[h] = true
				case err != nil && !errors.Is(err, ErrNotFound) && firstErr == nil:
					firstErr = err
				}
				mu.Unlock()
			}
		})
	}
	for h := range suspect {
		work <- h
	}
	close(work)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}

	old := map[Hash]bool{}
	for h := range bad {
		if moving[h] {
			old[h] = true
		}
	}
	if len(old) > 0 {
		if err := s.data.salvage(old, func(h Hash) { delete(bad, h) }); err != nil {
			return err
		}
	}
	for h := range bad {
		if err := s.drop(h); err != nil {
			return err
		}
	}
	s.log.Info("checked recent chunks after an unclean stop", "checked", len(suspect), "dropped", len(bad))
	return nil
}

// drop removes a chunk with all its stamps, when opening.
func (s *store) drop(h Hash) error {
	txn := s.db.NewTransaction(true)
	defer txn.Discard()
	var ins []Info
	it := txn.NewIterator(badger.IteratorOptions{Prefix: hashKey(stampPrefix, h)})
	for it.Rewind(); it.Valid(); it.Next() {
		in, err := decodeInfo(it.Item())
		if err != nil {
			it.Close()
			return err
		}
		ins = append(ins, in)
	}
	it.Close()
	for _, in := range ins {
		if err := txn.Delete(stampKey(h, in.Stamp)); err != nil {
			return err
		}
	}
	after, err := s.data.remove(txn, h)
	if err != nil {
		return err
	}
	if err := s.commit(txn); err != nil {
		return err
	}
	if len(ins) > 0 {
		s.used -= uint64(ins[0].Size)
		s.count--
	}
	if after != nil {
		return after()
	}
	return nil
}

// readMoving returns what addMoving noted: chunks, and files of the value log.
func (s *store) readMoving() (hashes map[Hash]bool, files []string, err error) {
	b, err := os.ReadFile(filepath.Join(s.dir, movingName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	hashes = map[Hash]bool{}
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSuffix(line, "\n")
		if h, err := ParseHash(line); err == nil {
			hashes[h] = true
		} else {
			files = append(files, line)
		}
	}
	return hashes, files, nil
}

// addMoving notes, on the disk, a file that is about to be collected and the
// chunks in it.
func (s *store) addMoving(file string, hashes []Hash) error {
	f, err := os.OpenFile(filepath.Join(s.dir, movingName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	b := fmt.Appendln(nil, filepath.Base(file))
	for _, h := range hashes {
		b = fmt.Appendln(b, h)
	}
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return syncDir(s.dir)
}

func (s *store) clearMoving() error {
	err := os.Remove(filepath.Join(s.dir, movingName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// startSyncing finishes opening: what the last user of the directory left is
// checked and synced, and from here SYNCED describes this one.
func (s *store) startSyncing(o Options, at int64, state string) error {
	s.last = at
	if state != stateClean && state != stateSync {
		if err := s.checkRecent(at); err != nil {
			return err
		}
	}
	state = stateOpen
	if o.Sync {
		state = stateSync
	}
	if err := s.syncAll(state); err != nil {
		return err
	}
	if err := s.clearMoving(); err != nil {
		return err
	}
	if !o.Sync {
		s.loop.Add(1)
		go s.syncLoop(o.syncEvery)
	}
	return nil
}
