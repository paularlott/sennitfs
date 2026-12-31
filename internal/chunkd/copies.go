package chunkd

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// Copies of the metadata are kept here for when all masters are lost, each on
// one of the disks. They are plain files that no record names, as they have to be
// found without a master. "sennit master backup" puts them here. Whether one is
// whole is checked by who reads it.

var copyName = regexp.MustCompile(`^sennit-\d{8}T\d{6}Z\.copy$`) // so they sort by time

type kept struct{ name, path string }

// copies lists those on all disks that work, the newest first.
func (s *Server) copies() (l []kept) {
	for _, d := range s.disks {
		d.use(func(chunkstore.Store) error {
			dir := filepath.Join(d.path, chunkstore.CopiesDir)
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if copyName.MatchString(e.Name()) {
					l = append(l, kept{e.Name(), filepath.Join(dir, e.Name())})
				}
			}
			return nil
		})
	}
	slices.SortFunc(l, func(a, b kept) int { return strings.Compare(b.name, a.name) })
	return l
}

func (s *Server) registerCopies(mux *http.ServeMux) {
	mux.HandleFunc("GET /copies", func(w http.ResponseWriter, r *http.Request) {
		l := []wire.CopyFile{}
		for _, c := range s.copies() {
			if fi, err := os.Stat(c.path); err == nil {
				l = append(l, wire.CopyFile{Name: c.name, Size: fi.Size()})
			}
		}
		wire.Answer(w, meta.Encode(l))
	})
	mux.HandleFunc("GET /copies/{name}", func(w http.ResponseWriter, r *http.Request) {
		for _, c := range s.copies() {
			if c.name == r.PathValue("name") {
				http.ServeFile(w, r, c.path)
				return
			}
		}
		wire.Fail(w, &meta.Error{Code: meta.NoEntry, Text: r.PathValue("name")})
	})
	mux.HandleFunc("PUT /copies/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		keep, err := strconv.Atoi(r.URL.Query().Get("keep"))
		if err != nil || keep < 1 || !copyName.MatchString(name) || r.ContentLength <= 0 {
			wire.Fail(w, &meta.Error{Code: meta.Invalid, Text: "copy " + name})
			return
		}
		if err := s.putCopy(name, r.Body, r.ContentLength); err != nil {
			wire.Fail(w, err)
			return
		}
		for i, c := range s.copies() {
			if i >= keep {
				if err := os.Remove(c.path); err != nil {
					s.log.Warn("deleting an old copy of the metadata", "error", err)
				}
			}
		}
		wire.Answer(w, nil)
	})
}

// putCopy stores a copy on the disk with the most room.
func (s *Server) putCopy(name string, r io.Reader, size int64) error {
	var to *disk
	most := uint64(0)
	for _, d := range s.disks {
		d.use(func(st chunkstore.Store) error {
			u, err := st.Usage()
			if err == nil && u.Free > most {
				to, most = d, u.Free
			}
			return err
		})
	}
	if to == nil || most < uint64(size) {
		return &meta.Error{Code: meta.Unavailable, Text: "no room for a copy of the metadata"}
	}
	dir := filepath.Join(to.path, chunkstore.CopiesDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// What a process that was killed left behind.
	old, _ := filepath.Glob(filepath.Join(dir, "new-*"))
	for _, p := range old {
		if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > time.Hour {
			os.Remove(p)
		}
	}
	f, err := os.CreateTemp(dir, "new-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // unless it was renamed
	n, err := io.Copy(f, r)
	if err == nil && n != size {
		err = fmt.Errorf("%d bytes came, not %d", n, size)
	}
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return meta.SyncDir(dir)
}
