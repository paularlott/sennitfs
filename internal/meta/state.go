package meta

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/dgraph-io/badger/v4"
	"github.com/dgraph-io/badger/v4/options"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/mlog"
)

// State is the masters' state in Badger. It implements mlog.StateMachine. What
// it lacks when it is opened is applied again from the log, which is only
// shortened after Sync.
type State struct {
	dir  string
	sync bool
	log  *slog.Logger

	mu sync.RWMutex // held for reading while db is used, for writing to replace it
	db *badger.DB
	at mlog.Position
}

var kApplied = key(kInfo, []byte("applied"))

// Open opens the state in a folder. Below it is one folder for the database in
// use, named in the file CURRENT.
//
// With sync off a power loss can do worse than lose the last writes: Badger
// starts a new file every 64 MiB, and may be left with the new one and without
// the end of the one before, which nothing would notice.
func Open(dir string, sync bool, log *slog.Logger) (*State, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &State{dir: dir, sync: sync, log: log}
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
	if s.db, err = openDB(filepath.Join(dir, string(cur)), sync, log); err != nil {
		return nil, err
	}
	if s.at, err = readApplied(s.db); err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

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

func openDB(dir string, sync bool, log *slog.Logger) (*badger.DB, error) {
	o := badger.DefaultOptions(dir).WithSyncWrites(sync).WithLogger(badgerLog{log}).
		WithCompression(options.None).WithBlockCacheSize(64 << 20).WithIndexCacheSize(32 << 20).
		WithMemTableSize(64 << 20).WithNumMemtables(3).WithNumCompactors(2).
		WithValueThreshold(64 << 10).WithValueLogFileSize(64 << 20).WithMetricsEnabled(false)
	if err := chunkstore.RemoveEmpty(o.Dir); err != nil {
		return nil, err
	}
	return badger.Open(o)
}

type badgerLog struct{ l *slog.Logger }

func (b badgerLog) Errorf(f string, a ...any) {
	b.l.Error("badger: " + strings.TrimSpace(fmt.Sprintf(f, a...)))
}
func (b badgerLog) Warningf(f string, a ...any) {
	b.l.Warn("badger: " + strings.TrimSpace(fmt.Sprintf(f, a...)))
}
func (b badgerLog) Infof(string, ...any)  {}
func (b badgerLog) Debugf(string, ...any) {}

// BadgerLogger passes Badger's warnings and errors on.
func BadgerLogger(l *slog.Logger) badger.Logger { return badgerLog{l} }

func readApplied(db *badger.DB) (p mlog.Position, err error) {
	err = db.View(func(b *badger.Txn) error {
		it, err := b.Get(kApplied)
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return it.Value(func(v []byte) error {
			p = mlog.Position{Epoch: be8u(v), Index: be8u(v[8:])}
			return nil
		})
	})
	return p, err
}

func (s *State) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

func (s *State) Applied() mlog.Position {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.at
}

func (s *State) Sync() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.db.Sync()
}

// Apply applies entries as one transaction, or as several if they are too much
// for one, each with the position it reaches.
func (s *State) Apply(entries []mlog.Entry) ([]any, error) {
	s.mu.Lock() // at changes with the data
	defer s.mu.Unlock()
	return s.apply(entries)
}

func (s *State) apply(entries []mlog.Entry) (res []any, err error) {
	res, err = s.applyOnce(entries)
	if errors.Is(err, badger.ErrTxnTooBig) && len(entries) > 1 {
		half := len(entries) / 2
		a, err := s.apply(entries[:half])
		if err != nil {
			return nil, err
		}
		b, err := s.apply(entries[half:])
		return append(a, b...), err
	}
	return res, err
}

func (s *State) applyOnce(entries []mlog.Entry) (res []any, err error) {
	b := s.db.NewTransaction(true)
	defer b.Discard()
	defer func() {
		if p := recover(); p != nil {
			se, ok := p.(storeError)
			if !ok {
				panic(p)
			}
			err = se.err
		}
	}()
	for _, e := range entries {
		var rep *Reply
		if len(e.Data) > 0 {
			var c Command
			if err := Decode(e.Data, &c); err != nil {
				return nil, fmt.Errorf("entry %d: %w", e.Index, err)
			}
			t := &tx{b: b, dirty: map[string][]byte{}, index: e.Index}
			rep = t.run(&c)
			if err := t.flush(); err != nil {
				return nil, err
			}
		}
		res = append(res, rep)
	}
	last := entries[len(entries)-1]
	if err := b.Set(kApplied, append(be8(last.Epoch), be8(last.Index)...)); err != nil {
		return nil, err
	}
	if err := b.Commit(); err != nil {
		return nil, err
	}
	s.at = mlog.Position{Epoch: last.Epoch, Index: last.Index}
	return res, nil
}

const snapMagic = "sennit-state-1\n"

// Snapshot writes the whole state: a header, then each key and value, then the
// checksum of it all.
func (s *State) Snapshot(w io.Writer) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(w, h), 1<<16)
	if _, err := bw.WriteString(snapMagic); err != nil {
		return err
	}
	if _, err := bw.Write(append(be8(s.at.Epoch), be8(s.at.Index)...)); err != nil {
		return err
	}
	err := s.db.View(func(b *badger.Txn) error {
		it := b.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			i := it.Item()
			if err := i.Value(func(v []byte) error {
				var n [8]byte
				binary.BigEndian.PutUint32(n[:], uint32(len(i.Key())))
				binary.BigEndian.PutUint32(n[4:], uint32(len(v)))
				bw.Write(n[:])
				bw.Write(i.Key())
				_, err := bw.Write(v)
				return err
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	bw.Write(make([]byte, 8))
	if err := bw.Flush(); err != nil {
		return err
	}
	_, err = w.Write(h.Sum(nil))
	return err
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
	db, err := openDB(dir, s.sync, s.log)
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
	wb := db.NewWriteBatch()
	defer wb.Cancel()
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
		if err := wb.Set(kv[:kl:kl], kv[kl:]); err != nil {
			return err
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
	if err := wb.Flush(); err != nil {
		return err
	}
	if got, err := readApplied(db); err != nil || got != at {
		return fmt.Errorf("snapshot says %v but holds %v: %v", at, got, err)
	}
	if err := db.Sync(); err != nil {
		return err
	}
	if err := SyncDir(dir); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.setCurrent(name); err != nil {
		return err
	}
	old := s.db
	s.db, s.at, ok = db, at, true
	oldDir := old.Opts().Dir
	if err := old.Close(); err != nil {
		s.log.Warn("closing the old state", "error", err)
	}
	return os.RemoveAll(oldDir)
}

// Digest is a hash of the whole state, equal on masters that are at the same
// position.
func (s *State) Digest() (at mlog.Position, sum string, err error) {
	h := sha256.New()
	s.mu.RLock()
	defer s.mu.RUnlock()
	err = s.db.View(func(b *badger.Txn) error {
		it := b.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			i := it.Item()
			if err := i.Value(func(v []byte) error {
				var n [8]byte
				binary.BigEndian.PutUint32(n[:], uint32(len(i.Key())))
				binary.BigEndian.PutUint32(n[4:], uint32(len(v)))
				h.Write(n[:])
				h.Write(i.Key())
				h.Write(v)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return s.at, fmt.Sprintf("%x", h.Sum(nil)), err
}
