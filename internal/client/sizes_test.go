package client

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// What is counted for the memory that is taken is about right.
func TestSizes(t *testing.T) {
	heap := func() int64 {
		var s runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&s)
		return int64(s.HeapAlloc)
	}
	for _, x := range []struct {
		name             string
		dirs, files, has int // has pieces known
		layers           int // on each
	}{{"few in each folder", 40_000, 3, 0, 0}, {"as in a project", 10_000, 10, 0, 0}, {"with where the content is", 10_000, 10, 1, 0},
		{"large files", 5000, 5, 4, 0}, {"changed files", 2000, 5, 1, 20}, {"many in each folder", 20, 5000, 0, 0}} {
		before := heap()
		m := &memory{c: &Client{cfg: Config{Remember: 1 << 40}}, seen: map[string]uint64{}, older: map[string]uint64{}}
		m.forget()
		ino := uint64(1)
		put := func(dir uint64, name string, kind meta.Kind) uint64 {
			ino++
			i := &meta.Inode{}
			if err := meta.Decode(meta.Encode(&meta.Inode{Ino: ino, Kind: kind, Parent: dir, Name: name, Size: 5000}), i); err != nil {
				t.Fatal(err)
			}
			m.putInode(i, 1)
			m.putEntry(dir, string([]byte(name)), ino, 1)
			if x.has > 0 && kind == meta.File {
				r := &meta.PiecesReply{Inode: i, Places: make([]meta.Place, x.has)}
				for n := range r.Places {
					r.Places[n].Copies = make([]meta.Copy, 2)
					r.Places[n].Piece.Layers = make([]meta.Layer, x.layers)
					r.Places[n].Layers = make([][]meta.Copy, x.layers)
					for l := range x.layers {
						r.Places[n].Layers[l] = make([]meta.Copy, 2)
					}
				}
				m.putPlaces(r, 1)
			}
			return ino
		}
		for d := range x.dirs {
			dir := put(1, fmt.Sprintf("folder%06d", d), meta.Dir)
			for f := range x.files {
				put(dir, fmt.Sprintf("SomeController%d.php", f), meta.File)
			}
		}
		took := heap() - before
		t.Logf("%s: %d MB, counted as %d MB, %d bytes for each file and folder", x.name, took>>20, m.size>>20, took/int64(len(m.inodes)))
		if m.size < took*3/4 || m.size > took*3/2 {
			t.Errorf("%s: %d bytes are counted as %d", x.name, took, m.size)
		}
		for m.recent.prev != &m.recent {
			m.dropOldest()
		}
		if m.size != 0 || len(m.inodes)+len(m.folders) != 0 {
			t.Errorf("%s: %d bytes are left of nothing", x.name, m.size)
		}
	}
}

// Only what is more than wanted and wasn't used for long goes, the oldest first,
// and never is there more than the most.
func TestOldDropped(t *testing.T) {
	const files = 10_000
	fill := func(most int64) *memory {
		m := &memory{c: &Client{cfg: Config{Remember: 2 * most, RememberMin: most, RememberAge: time.Minute}}, seen: map[string]uint64{}, older: map[string]uint64{}}
		m.forget()
		m.used = watch.Now() - time.Hour
		for n := range uint64(files) {
			m.putInode(&meta.Inode{Ino: n + 2, Parent: 1, Name: "name"}, 1)
			m.room()
		}
		m.used = watch.Now()
		return m
	}
	tidy := func(m *memory) {
		for range 10 {
			m.tidyAt = 0
			m.tidy()
		}
	}
	each := int64(inodeSize + 4)

	m := fill(files * each)
	if tidy(m); len(m.inodes) != files {
		t.Errorf("%d of %d are left, though there is room", len(m.inodes), files)
	}

	m = fill(files * each * 6 / 10)
	for n := range uint64(1000) { // of the oldest
		m.known(n + 2)
	}
	if tidy(m); m.size > m.c.cfg.RememberMin || m.size < m.c.cfg.RememberMin-each {
		t.Errorf("%d bytes are left, not %d", m.size, m.c.cfg.RememberMin)
	}
	for n := range uint64(files) {
		if has := m.inodes[n+2] != nil; has != (n < 1000 || n >= files*4/10+1000) {
			t.Fatalf("%d is there: %v", n, has)
		}
	}

	m = fill(files * each / 10)
	if len(m.inodes) != files/5 || m.inodes[2] != nil || m.inodes[files+1] == nil {
		t.Errorf("%d are there, not the newest %d", len(m.inodes), files/5)
	}
	for n := range m.inodes {
		m.known(n)
	}
	if tidy(m); len(m.inodes) != files/5 {
		t.Errorf("%d are left of %d in use", len(m.inodes), files/5)
	}
	if n := 0; true {
		for x := m.recent.next; x != &m.recent; x = x.next {
			n++
		}
		if n != len(m.inodes) {
			t.Errorf("%d are listed of %d", n, len(m.inodes))
		}
	}
}
