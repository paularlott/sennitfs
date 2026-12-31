// Package room is for working on when a disk is full: a reserve that is let go
// of then, and files for Pebble that wait for room.
package room

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
)

// ErrNone says that a disk has no room for what had to be written. None of that
// was, and it can be tried again.
var ErrNone = errors.New("no room on the disk")

// Lacks says whether an error is about room.
func Lacks(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || errors.Is(err, ErrNone)
}

// Free is how much of a folder's disk can be written to.
func Free(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// Reserve is a file with nothing in it that matters. Without the little it
// takes nothing could be deleted once something else has filled the disk to the
// last byte: that has to be written down first.
type Reserve struct {
	path string
	size int64

	mu    sync.Mutex
	there bool
}

// NewReserve finds or will make the file of that name.
func NewReserve(dir, name string, size int64) *Reserve {
	r := &Reserve{path: filepath.Join(dir, name), size: size}
	os.Remove(r.path + ".new")
	fi, err := os.Stat(r.path)
	r.there = err == nil && fi.Size() > 0
	return r
}

// There says whether it is.
func (r *Reserve) There() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.there
}

// Release makes room, and says whether there was any to make.
func (r *Reserve) Release() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.there {
		return false
	}
	r.there = false
	return os.Remove(r.path) == nil
}

// Restore makes it again if there is so much besides.
func (r *Reserve) Restore(besides uint64) error {
	if r == nil || r.There() {
		return nil
	}
	if free, err := Free(filepath.Dir(r.path)); err != nil || free < besides+uint64(r.size) {
		return err
	}
	return r.Refill()
}

// Refill makes it again, of whatever is left if that is less than it should be.
func (r *Reserve) Refill() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.there {
		return nil
	}
	tmp := r.path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// Some file systems would keep zeros as nothing.
	b := make([]byte, 1<<20)
	rand.Read(b)
	for at := int64(0); at < r.size && err == nil; at += int64(len(b)) {
		_, err = f.Write(b[:min(int64(len(b)), r.size-at)])
	}
	if fi, e := f.Stat(); Lacks(err) && e == nil && fi.Size() > 0 {
		err = nil
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(tmp, r.path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	r.there = true
	return nil
}

// FS is files for Pebble. It ends the program when a file that says what else
// there is can't be written, so what finds no room waits here until there is.
type FS struct {
	vfs.FS
	dir     string
	log     *slog.Logger
	reserve *Reserve
	waiting atomic.Int32
	failed  atomic.Int32 // times in a row that the disk did
	pause   time.Duration
}

// ErrFails says that a disk doesn't take what is to be written.
var ErrFails = errors.New("the disk fails")

// NewFS makes one for a folder. Reserve may be nil.
func NewFS(inner vfs.FS, dir string, reserve *Reserve, log *slog.Logger) *FS {
	return &FS{FS: inner, dir: dir, reserve: reserve, log: log, pause: time.Second}
}

func (f *FS) Unwrap() vfs.FS { return f.FS }

// Waiting says that something waits for room. Whoever changes anything then may
// come to wait as well.
func (f *FS) Waiting() bool { return f.waiting.Load() > 0 }

// rest waits after the disk failed, longer each time. Pebble tries again at once
// and for ever, a thousand times a second, and logs each.
func (f *FS) rest(err error) error {
	if errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EROFS) {
		time.Sleep(f.pause << min(f.failed.Add(1)-1, 6))
	}
	return err
}

// Do calls fn, but doesn't wait for it any longer once that waits for room. Then
// it returns ErrNone, and fn goes on by itself. With a disk that fails it is the
// same, with ErrFails.
func (f *FS) Do(fn func() error) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-t.C:
			why := ErrNone
			if !f.Waiting() {
				why = ErrFails
			}
			if f.Waiting() || f.failed.Load() > 0 {
				select {
				case err := <-done:
					return err
				default:
					return why
				}
			}
		}
	}
}

// again calls fn until there is room for it.
func (f *FS) again(fn func() error) error {
	err := fn()
	if !lacks(err) {
		return err
	}
	if f.reserve.Release() {
		if err = fn(); !lacks(err) {
			return err
		}
	}
	if f.waiting.Add(1) == 1 {
		f.log.Error("the disk is full to the last byte, waiting for room", "in", f.dir)
	}
	begun := time.Now()
	for lacks(err) {
		time.Sleep(200 * time.Millisecond)
		err = fn()
	}
	if f.waiting.Add(-1) == 0 {
		f.log.Info("there is room again", "in", f.dir, "waited", time.Since(begun).Round(time.Second))
	}
	return err
}

func lacks(err error) bool { return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) }

func (f *FS) opens(fn func() (vfs.File, error)) (vfs.File, error) {
	var file vfs.File
	err := f.again(func() (err error) { file, err = fn(); return err })
	if err != nil {
		return nil, f.rest(err)
	}
	return &patient{file, f}, nil
}

func (f *FS) Create(name string, c vfs.DiskWriteCategory) (vfs.File, error) {
	return f.opens(func() (vfs.File, error) { return f.FS.Create(name, c) })
}

func (f *FS) OpenReadWrite(name string, c vfs.DiskWriteCategory, o ...vfs.OpenOption) (vfs.File, error) {
	return f.opens(func() (vfs.File, error) { return f.FS.OpenReadWrite(name, c, o...) })
}

func (f *FS) ReuseForWrite(from, to string, c vfs.DiskWriteCategory) (vfs.File, error) {
	return f.opens(func() (vfs.File, error) {
		file, err := f.FS.ReuseForWrite(from, to, c)
		if errors.Is(err, fs.ErrNotExist) { // it was renamed the time before
			return f.FS.OpenReadWrite(to, c)
		}
		return file, err
	})
}

func (f *FS) Link(from, to string) error { return f.again(func() error { return f.FS.Link(from, to) }) }
func (f *FS) Rename(from, to string) error {
	return f.again(func() error { return f.FS.Rename(from, to) })
}
func (f *FS) MkdirAll(dir string, perm os.FileMode) error {
	return f.again(func() error { return f.FS.MkdirAll(dir, perm) })
}

type patient struct {
	vfs.File
	fs *FS
}

// Write goes on where it had to stop. A flush that failed isn't tried again: what
// it was for may be gone.
func (p *patient) Write(b []byte) (done int, err error) {
	err = p.fs.again(func() error {
		n, err := p.File.Write(b[done:])
		done += n
		return err
	})
	return done, p.fs.rest(err)
}

func (p *patient) WriteAt(b []byte, at int64) (done int, err error) {
	err = p.fs.again(func() error {
		n, err := p.File.WriteAt(b[done:], at+int64(done))
		done += n
		return err
	})
	return done, err
}

func (p *patient) Sync() error { return p.synced(p.File.Sync()) }

func (p *patient) SyncData() error { return p.synced(p.File.SyncData()) }

func (p *patient) synced(err error) error {
	if err == nil {
		p.fs.failed.Store(0)
	}
	return p.fs.rest(err)
}

// Preallocate only makes later writes faster.
func (p *patient) Preallocate(at, n int64) error {
	if err := p.File.Preallocate(at, n); !lacks(err) {
		return err
	}
	return nil
}
