package client

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

// diskCache keeps chunks in a folder on a disk of this machine. Any number of
// processes can use the same folder at once, without knowing of each other:
//
//   - A chunk is a file named by the hash of its content. So it is never out of
//     date, and what is read is checked against its name. Files are renamed into
//     place and never changed. Nothing is flushed: one that a power loss damaged
//     is found when it is read, and removed.
//   - The files are spread over cacheFolders folders, about evenly as the names
//     are hashes. Each folder has its part of the size, and whoever wrote a
//     while into one removes what wasn't used for longest there. So nobody has
//     to know what all of them hold. A file's time is when it was last used.
type diskCache struct {
	at    string
	max   int64 // for each folder
	plain bool
	log   *slog.Logger

	queue   chan waiting
	waiting atomic.Int64 // bytes in queue
	done    sync.WaitGroup
	stop    chan struct{}
	once    sync.Once

	since  [cacheFolders]atomic.Int64 // bytes written since the last tidying
	tidies [cacheFolders]sync.Mutex
	paused atomic.Int64 // until then nothing is written, in Unix ns
}

// waiting is a chunk to be written.
type waiting struct {
	h meta.Hash
	b []byte
}

const (
	cacheFolders = 64
	cacheQueue   = 32 << 20        // bytes waiting to be written, more isn't kept
	cacheUsed    = 5 * time.Minute // a file's time is at most this wrong
	cacheTemp    = "new-"
)

// ParseCache reads folder=size.
func ParseCache(s string) (folder string, size int64, err error) {
	i := strings.LastIndexByte(s, '=')
	if i <= 0 {
		return "", 0, fmt.Errorf("disk cache %q: it has to be a folder and a size, like /var/cache/sennitfs=10GB", s)
	}
	n, err := humanize.ParseBytes(s[i+1:])
	if err != nil || n > 1<<60 {
		return "", 0, fmt.Errorf("disk cache %q: what is after = has to be a size, like 10GB", s)
	}
	if n < 1e9 {
		return "", 0, fmt.Errorf("disk cache %q: 1GB is the least", s)
	}
	return s[:i], int64(n), nil
}

func newDiskCache(at string, size int64, plain bool, log *slog.Logger) (*diskCache, error) {
	d := &diskCache{at: at, max: size / cacheFolders, plain: plain, log: log, queue: make(chan waiting, 4096), stop: make(chan struct{})}
	for i := range cacheFolders {
		if err := os.MkdirAll(d.folder(i), 0700); err != nil {
			return nil, fmt.Errorf("disk cache: %w", err)
		}
		// Only this user may see what is in it. The folder above may be one that
		// others use as well, so it stays as it is.
		if err := os.Chmod(d.folder(i), 0700); err != nil {
			return nil, fmt.Errorf("disk cache: %w", err)
		}
	}
	f, err := os.CreateTemp(d.folder(0), cacheTemp)
	if err != nil {
		return nil, fmt.Errorf("disk cache: %w", err)
	}
	f.Close()
	os.Remove(f.Name())
	for range 2 {
		d.done.Go(d.write)
	}
	d.done.Go(func() { // the size may be another one than last time
		for i := range cacheFolders {
			select {
			case <-d.stop:
				return
			default:
				d.tidy(i)
			}
		}
	})
	return d, nil
}

func (d *diskCache) folder(i int) string { return filepath.Join(d.at, fmt.Sprintf("%02x", i)) }

func (d *diskCache) file(h meta.Hash) (folder int, path string) {
	folder = int(h[0]) % cacheFolders
	return folder, filepath.Join(d.folder(folder), hex.EncodeToString(h[:]))
}

func (d *diskCache) has(h meta.Hash) bool {
	_, path := d.file(h)
	_, err := os.Lstat(path)
	return err == nil
}

// get returns a chunk, or nil.
func (d *diskCache) get(h meta.Hash) []byte {
	_, path := d.file(h)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	b := raw
	if len(raw) > 0 {
		b = raw[1:]
		if raw[0] == 1 {
			b, err = chunkstore.Unpack(b)
		}
	}
	if len(raw) == 0 || err != nil || chunkstore.Sum(b) != h {
		d.log.Warn("a chunk in the disk cache is damaged, it is removed", "file", path)
		os.Remove(path)
		return nil
	}
	if i, err := os.Stat(path); err == nil && time.Since(i.ModTime()) > cacheUsed {
		now := time.Now()
		os.Chtimes(path, now, now)
	}
	return b
}

// put has a chunk written soon. If more is waiting than the disk keeps up with
// it isn't, as nobody should wait for a cache.
func (d *diskCache) put(h meta.Hash, b []byte) {
	if len(b) == 0 || time.Now().UnixNano() < d.paused.Load() {
		return
	}
	if d.waiting.Add(int64(len(b))) > cacheQueue {
		d.waiting.Add(-int64(len(b)))
		return
	}
	select {
	case d.queue <- waiting{h, b}:
	default:
		d.waiting.Add(-int64(len(b)))
	}
}

func (d *diskCache) write() {
	for {
		select {
		case <-d.stop:
			return
		case x := <-d.queue:
			if err := d.save(x.h, x.b); err != nil {
				// Full, most likely. Without it all goes on as before, only slower.
				if now := time.Now(); d.paused.Swap(now.Add(time.Minute).UnixNano()) < now.UnixNano() {
					d.log.Warn("the disk cache can't be written, trying again in a minute", "error", err)
				}
			}
			d.waiting.Add(-int64(len(x.b)))
		}
	}
}

func (d *diskCache) save(h meta.Hash, b []byte) error {
	n, path := d.file(h)
	if _, err := os.Lstat(path); err == nil {
		return nil // this or another process has it already
	}
	kind := []byte{0}
	if !d.plain {
		if p := chunkstore.Pack(b); p != nil {
			kind[0], b = 1, p
		}
	}
	tmp := filepath.Join(d.folder(n), fmt.Sprintf("%s%016x", cacheTemp, rand.Uint64()))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, fs.ErrNotExist) { // somebody emptied the cache
		if err = os.MkdirAll(d.folder(n), 0700); err == nil {
			f, err = os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		}
	}
	if err != nil {
		return err
	}
	_, err = f.Write(append(kind, b...))
	if err2 := f.Close(); err == nil {
		err = err2
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if d.since[n].Add(room(int64(len(b)+1))) > d.max/32 {
		d.tidy(n)
	}
	return nil
}

// room is what a file takes on the disk.
func room(size int64) int64 { return (size + 4095) &^ 4095 }

// tidy makes room in a folder if it is almost full: what wasn't used for longest
// goes. Others may write to it or tidy it meanwhile, so files can be gone.
func (d *diskCache) tidy(n int) {
	if !d.tidies[n].TryLock() {
		return
	}
	defer d.tidies[n].Unlock()
	d.since[n].Store(0)
	l, err := os.ReadDir(d.folder(n))
	if err != nil {
		return
	}
	type file struct {
		name string
		used int64
		size int64
	}
	var files []file
	var sum int64
	for _, e := range l {
		i, err := e.Info()
		if err != nil || !i.Mode().IsRegular() {
			continue
		}
		// Only what this made: the folder may have been given by mistake.
		if strings.HasPrefix(e.Name(), cacheTemp) {
			if time.Since(i.ModTime()) > time.Hour { // its process ended in the middle
				os.Remove(filepath.Join(d.folder(n), e.Name()))
			}
			continue
		}
		if len(e.Name()) != 2*len(meta.Hash{}) {
			continue
		}
		files = append(files, file{e.Name(), i.ModTime().UnixNano(), room(i.Size())})
		sum += room(i.Size())
	}
	if sum <= d.max-d.max/16 {
		return
	}
	slices.SortFunc(files, func(a, b file) int {
		if a.used < b.used {
			return -1
		} else if a.used > b.used {
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for _, f := range files {
		if sum <= d.max-d.max/8 {
			break
		}
		if err := os.Remove(filepath.Join(d.folder(n), f.name)); err == nil || errors.Is(err, fs.ErrNotExist) {
			sum -= f.size
		}
	}
}

func (d *diskCache) close() {
	d.once.Do(func() { close(d.stop) })
	d.done.Wait()
}
