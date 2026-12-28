package chunkstore

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/dgraph-io/badger/v4"
)

// filesData keeps each chunk in a file, chunks/ab/c/abc....
//
// 256 × 16 folders hold about 250 files each for 1 TB of 1 MiB chunks. Writing
// goes: temporary file, rename, then the stamp; deleting: the stamp, then the
// file. So a crash can leave a file without a stamp but not the reverse.
type filesData struct {
	s     *store
	root  string
	tmp   string
	sync  bool
	mu    sync.Mutex
	known map[string]bool // folders that are there
}

func (s *store) openFiles(o Options) error {
	d := &filesData{s: s, root: filepath.Join(s.dir, chunksName), tmp: filepath.Join(s.dir, tmpName), sync: o.Sync, known: map[string]bool{}}
	s.data = d
	if err := os.RemoveAll(d.tmp); err != nil { // left by a crash
		return err
	}
	for _, dir := range []string{d.root, d.tmp} {
		if err := makeDir(dir, true); err != nil {
			return err
		}
	}
	var err error
	// No value is large enough for the value log here.
	s.db, err = openDB(filepath.Join(s.dir, indexName), 16<<20, o.Sync, s.blog)
	return err
}

func (d *filesData) folder(h Hash) (outer, inner string) {
	x := hex.EncodeToString(h[:2])
	outer = filepath.Join(d.root, x[:2])
	return outer, filepath.Join(outer, x[2:3])
}

func (d *filesData) path(h Hash) string {
	_, inner := d.folder(h)
	return filepath.Join(inner, h.String())
}

func (d *filesData) read(h Hash) ([]byte, error) {
	b, err := os.ReadFile(d.path(h))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, errors.Join(ErrCorrupt, err)
	}
	if Sum(b) != h {
		return nil, ErrCorrupt
	}
	return b, nil
}

func (d *filesData) write(_ *badger.Txn, h Hash, data []byte) error {
	outer, inner := d.folder(h)
	if err := d.makeFolders(outer, inner); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(d.tmp, h.String()), filepath.Join(inner, h.String()), data, d.sync); err != nil {
		return err
	}
	if d.sync {
		return syncDir(inner)
	}
	return nil
}

func (d *filesData) makeFolders(outer, inner string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, dir := range []string{outer, inner} {
		if d.known[dir] {
			continue
		}
		if err := makeDir(dir, d.sync); err != nil {
			return err
		}
		d.known[dir] = true
	}
	return nil
}

func (d *filesData) remove(_ *badger.Txn, h Hash) (func() error, error) {
	return func() error {
		if err := os.Remove(d.path(h)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}, nil
}

func (d *filesData) each(fn func(Hash) error) error {
	// ReadDir sorts by name, and hex sorts as the bytes do.
	outer, err := os.ReadDir(d.root)
	if err != nil {
		return err
	}
	for _, o := range outer {
		inner, err := os.ReadDir(filepath.Join(d.root, o.Name()))
		if err != nil {
			return err
		}
		for _, i := range inner {
			files, err := os.ReadDir(filepath.Join(d.root, o.Name(), i.Name()))
			if err != nil {
				return err
			}
			for _, f := range files {
				h, err := ParseHash(f.Name())
				if err != nil {
					continue // not ours
				}
				if err := fn(h); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// reclaim has nothing to do: removing a file gives its space back.
func (d *filesData) reclaim(context.Context, bool) error { return nil }

func (d *filesData) salvage(map[Hash]bool, func(Hash)) error { return nil }
