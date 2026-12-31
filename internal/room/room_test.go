package room

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
)

// small is a disk that has room for some bytes only, for whatever isn't removed.
type small struct {
	vfs.FS
	left atomic.Int64
	dead atomic.Bool
}

type smallFile struct {
	vfs.File
	d *small
}

func (s *small) Create(name string, c vfs.DiskWriteCategory) (vfs.File, error) {
	if s.dead.Load() {
		return nil, &os.PathError{Op: "create", Path: name, Err: syscall.EROFS}
	}
	if s.left.Load() <= 0 {
		return nil, &os.PathError{Op: "create", Path: name, Err: syscall.ENOSPC}
	}
	f, err := s.FS.Create(name, c)
	return &smallFile{f, s}, err
}

func (f *smallFile) Write(b []byte) (int, error) {
	n := min(int64(len(b)), max(f.d.left.Load(), 0))
	f.d.left.Add(-n)
	m, err := f.File.Write(b[:n])
	if err == nil && int(n) < len(b) {
		err = &os.PathError{Op: "write", Err: syscall.ENOSPC}
	}
	return m, err
}

type fatal struct{ t *testing.T }

func (fatal) Infof(string, ...any)        {}
func (fatal) Errorf(string, ...any)       {}
func (f fatal) Fatalf(s string, a ...any) { panic(fmt.Sprintf(s, a...)) }

// Pebble waits for room at whatever place that is missing, says so, and has
// everything afterwards.
func TestPebbleWaits(t *testing.T) {
	for left := int64(0); left < 6000; left += 499 {
		dir := t.TempDir()
		disk := &small{FS: vfs.Default}
		disk.left.Store(1 << 30)
		f := NewFS(disk, dir, nil, slog.New(slog.DiscardHandler))
		o := func() *pebble.Options {
			return &pebble.Options{DisableWAL: true, FormatMajorVersion: pebble.FormatNewest, FS: f, Logger: fatal{t}, MaxManifestFileSize: 1}
		}
		db, err := pebble.Open(dir, o())
		if err != nil {
			t.Fatal(err)
		}
		disk.left.Store(left)
		for i := range 5 {
			for k := range 20 {
				if err := db.Set(fmt.Appendf(nil, "%d-%d", i, k), make([]byte, 100), pebble.NoSync); err != nil {
					t.Fatal(err)
				}
			}
			if err = f.Do(db.Flush); err != nil {
				break
			}
		}
		if !errors.Is(err, ErrNone) && left < 500 {
			t.Fatal("it found room", left, err)
		}
		if v, c, err := db.Get([]byte("0-0")); err != nil || len(v) != 100 {
			t.Fatal("not readable", err)
		} else {
			c.Close()
		}
		disk.left.Store(1 << 30)
		if err := errors.Join(db.Flush(), db.Close()); err != nil {
			t.Fatal(err)
		}
		if f.Waiting() {
			t.Fatal("still waiting")
		}
		if db, err = pebble.Open(dir, o()); err != nil {
			t.Fatal(left, err)
		}
		if _, c, err := db.Get([]byte("0-19")); err != nil {
			t.Fatal(err)
		} else {
			c.Close()
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReserve(t *testing.T) {
	dir := t.TempDir()
	r := NewReserve(dir, "reserve", 3<<20)
	if r.Release() {
		t.Fatal("there is none yet")
	}
	if err := r.Restore(1 << 62); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "reserve")); err == nil {
		t.Fatal("made although there isn't room")
	}
	if err := r.Restore(0); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "reserve")); err != nil || fi.Size() != 3<<20 {
		t.Fatal(fi, err)
	}
	r = NewReserve(dir, "reserve", 3<<20)
	if !r.Release() || r.Release() {
		t.Fatal("released once")
	}

	// What finds no room gets it from the reserve.
	if err := r.Restore(0); err != nil {
		t.Fatal(err)
	}
	f := NewFS(vfs.Default, dir, r, slog.New(slog.DiscardHandler))
	n, begun := 0, time.Now()
	err := f.again(func() error {
		if n++; n == 1 {
			return syscall.ENOSPC
		}
		return nil
	})
	if err != nil || n != 2 || time.Since(begun) > 100*time.Millisecond {
		t.Fatal(err, n)
	}
}

// A disk that died is tried again now and then, and nobody waits for it.
func TestDeadDisk(t *testing.T) {
	dir := t.TempDir()
	disk := &small{FS: vfs.Default}
	disk.left.Store(1 << 30)
	f := NewFS(disk, dir, nil, slog.New(slog.DiscardHandler))
	f.pause = 5 * time.Millisecond
	db, err := pebble.Open(dir, &pebble.Options{DisableWAL: true, FormatMajorVersion: pebble.FormatNewest, FS: f, Logger: fatal{t}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("a"), []byte("b"), pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	disk.dead.Store(true)
	if err := f.Do(db.Flush); !errors.Is(err, ErrFails) {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := f.failed.Load(); n < 2 || n > 10 {
		t.Error("tried", n, "times")
	}
	disk.dead.Store(false) // it was only a loose cable
	if err := db.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Do(db.Close); err != nil {
		t.Fatal(err)
	}
}
