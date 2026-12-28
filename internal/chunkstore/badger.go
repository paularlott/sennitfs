package chunkstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/dgraph-io/badger/v4"
)

// The value log is cut into files of this size, and space comes back a file at
// a time. Badger keeps each open and mapped: 1 TB is 4,000 of them.
const defaultValueLogFileSize = 256 << 20

// A value log file is rewritten when this much of it is garbage. Lower gives
// more space back and writes more: at 0.3 up to 2.3 bytes for each byte freed.
const gcRatio = 0.3

// badgerData keeps content in Badger's value log, in the same transaction as
// its stamp.
type badgerData struct {
	s   *store
	dir string
}

func (s *store) openBadger(o Options) error {
	d := &badgerData{s: s, dir: filepath.Join(s.dir, badgerName)}
	s.data = d
	// Badger reads the newest value log file when opening and cuts it off at the
	// first damaged entry, along with everything good after it.
	files, err := valueLogFiles(d.dir)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		if _, err := d.reseal(files[len(files)-1]); err != nil {
			return err
		}
	}
	if err := d.recount(); err != nil {
		return err
	}
	s.db, err = openDB(d.dir, o.valueLogFileSize, o.Sync, s.blog)
	return err
}

func (d *badgerData) read(h Hash) ([]byte, error) {
	// Badger logs a value it can't read, and returns an empty one. That also
	// happens to a good one if garbage collection moves it between finding and
	// reading it, so look again before calling it damaged.
	for range 3 {
		data, err := d.readOnce(h)
		if err != nil {
			return nil, err
		}
		if Sum(data) == h {
			return data, nil
		}
	}
	return nil, ErrCorrupt
}

func (d *badgerData) readOnce(h Hash) (data []byte, err error) {
	defer d.s.catchFault(&err)()
	err = d.s.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(hashKey(dataPrefix, h))
		if errors.Is(err, badger.ErrKeyNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		data, err = item.ValueCopy(nil)
		return err
	})
	return data, err
}

// catchFault turns a memory fault into ErrCorrupt. Badger reads the value log
// through a memory map, where a bad sector isn't an error but a signal that
// would end the process.
//
// Badger holds a lock on the file at that moment and never lets go of it, so
// afterwards collecting that file, or closing, would wait for ever. The store
// goes on reading and writing, but Reclaim refuses.
func (s *store) catchFault(err *error) func() {
	old := debug.SetPanicOnFault(true)
	return func() {
		debug.SetPanicOnFault(old)
		r := recover()
		if r == nil {
			return
		}
		if f, ok := r.(interface {
			error
			Addr() uintptr
		}); ok {
			s.faulted.Store(true)
			*err = fmt.Errorf("%w: reading the disk failed: %v", ErrCorrupt, f)
			return
		}
		panic(r)
	}
}

func (d *badgerData) write(txn *badger.Txn, h Hash, data []byte) error {
	return txn.Set(hashKey(dataPrefix, h), data)
}

func (d *badgerData) remove(txn *badger.Txn, h Hash) (func() error, error) {
	return nil, txn.Delete(hashKey(dataPrefix, h))
}

func (d *badgerData) each(fn func(Hash) error) error {
	return d.s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte{dataPrefix}})
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if err := fn(keyHash(it.Item().Key())); err != nil {
				return err
			}
		}
		return nil
	})
}

// reclaim makes Badger give space back.
//
// Its garbage collection only looks at how much of each file is garbage, which
// is counted when compaction drops an old version. After a delete, though, the
// marker sits in memory, often for hours as the keys are small, then in the
// tree above the old version. So first everything in memory is written out,
// and the tree is merged to one level.
func (d *badgerData) reclaim(ctx context.Context, compact bool) (err error) {
	if compact {
		if err := d.compact(); err != nil {
			return err
		}
	}
	checked := map[string]bool{}
	defer func() {
		// Every step was synced, so nothing is on the move any more.
		if !d.s.blog.syncFailed.Load() {
			err = errors.Join(err, d.s.clearMoving())
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Garbage collection stops at a damaged entry and then deletes the file,
		// with the good ones after it.
		files, live, err := d.garbage()
		if err != nil {
			return err
		}
		// The live part of a file is copied before the file goes, and a disk that is
		// really full would end the process.
		_, free, err := diskSpace(d.dir)
		if err != nil {
			return err
		}
		if free < live+16<<20 {
			return ErrFull
		}
		for _, f := range files {
			if checked[f] {
				continue
			}
			hashes, err := d.reseal(f)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !d.s.sync {
				if err := d.s.addMoving(f, hashes); err != nil {
					return err
				}
			}
			checked[f] = true
		}
		switch err := d.collect(); {
		case errors.Is(err, badger.ErrNoRewrite):
			return nil
		case err != nil:
			return err
		}
	}
}

// collect rewrites one file. Badger removes the old one at once, though with
// Sync off the new copies may not be on the disk. An open iterator makes it
// wait, until they are.
func (d *badgerData) collect() error {
	if d.s.sync {
		return d.runGC()
	}
	txn := d.s.db.NewTransaction(false)
	it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte{flushKey}})
	err := d.runGC()
	if err == nil {
		if err := d.s.syncAll(stateOpen); err != nil {
			return err // and leave the iterator open, which keeps the file
		}
	}
	it.Close()
	txn.Discard()
	return err
}

func (d *badgerData) runGC() (err error) {
	if raceDetector {
		d.s.gate.Lock()
		defer d.s.gate.Unlock()
	}
	defer d.s.catchFault(&err)()
	return d.s.db.RunValueLogGC(gcRatio)
}

func (d *badgerData) compact() error {
	if err := d.flush(); err != nil {
		return err
	}
	return d.s.db.Flatten(1)
}

// flush writes what is in memory to the tree. Badger has no call for that, but
// DropPrefix does it on the way. It refuses writes meanwhile, hence the gate,
// which also makes sure that no transaction is old enough to need the
// deleted versions.
func (d *badgerData) flush() error {
	s := d.s
	s.gate.Lock()
	defer s.gate.Unlock()
	err := s.db.Update(func(txn *badger.Txn) error { return txn.Set([]byte{flushKey}, nil) })
	if err != nil {
		return err
	}
	// Compaction keeps versions newer than the last finished read, which is
	// noted a moment after it finishes.
	if err := s.db.View(func(*badger.Txn) error { return nil }); err != nil {
		return err
	}
	time.Sleep(5 * time.Millisecond)
	return s.db.DropPrefix([]byte{flushKey})
}

// recount is for a Reclaim that a crash ended. A file that was emptied but not
// yet removed no longer counts as garbage, and would stay for ever. So count
// all of it: Badger still keeps whatever turns out to be in use. It must not
// be running.
func (d *badgerData) recount() error {
	_, files, err := d.s.readMoving()
	if err != nil || len(files) == 0 {
		return err
	}
	path := filepath.Join(d.dir, discardName)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, name := range files {
		var fid uint64
		if _, err := fmt.Sscanf(name, "%d.vlog", &fid); err != nil {
			continue // cut off
		}
		fi, err := os.Stat(filepath.Join(d.dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for e := b; len(e) >= 32; e = e[16:] { // the last pair stays empty
			at := binary.BigEndian.Uint64(e)
			if at == 0 {
				clear(e[16:32])
			}
			if at == 0 || at == fid {
				binary.BigEndian.PutUint64(e, fid)
				binary.BigEndian.PutUint64(e[8:], uint64(fi.Size()))
				break
			}
		}
	}
	return writeFile(path+".new", path, b, true)
}

// discardName is where Badger counts garbage: pairs of file number and bytes,
// up to a zero file number (badger v4.9, discard.go).
const discardName = "DISCARD"

// garbage returns the value log files that Badger may collect next. Some
// that are close to it are included. live is the most that one of them has to
// keep.
func (d *badgerData) garbage() (out []string, live uint64, err error) {
	files, err := valueLogFiles(d.dir)
	if err != nil || len(files) == 0 {
		return nil, 0, err
	}
	files = files[:len(files)-1] // never the newest, which is being written
	b, err := os.ReadFile(filepath.Join(d.dir, discardName))
	if err != nil {
		return nil, 0, err
	}
	bytes := map[string]uint64{}
	for ; len(b) >= 16; b = b[16:] {
		fid := binary.BigEndian.Uint64(b)
		if fid == 0 {
			break
		}
		bytes[filepath.Join(d.dir, fmt.Sprintf("%06d.vlog", fid))] = binary.BigEndian.Uint64(b[8:])
	}
	for _, f := range files {
		fi, err := os.Stat(f)
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed once the last iterator closed
		}
		if err != nil {
			return nil, 0, err
		}
		if float64(bytes[f]) >= gcRatio*0.8*float64(fi.Size()) {
			out = append(out, f)
			live = max(live, uint64(fi.Size())-min(uint64(fi.Size()), bytes[f]))
		}
	}
	return out, live, nil
}

// valueLogFiles returns the value log's files, oldest first.
func valueLogFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range entries { // sorted, and the numbers have leading zeros
		if filepath.Ext(e.Name()) == ".vlog" {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, err
}
