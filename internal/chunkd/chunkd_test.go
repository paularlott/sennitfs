package chunkd

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

func config(t *testing.T) Config {
	dir := t.TempDir()
	c := Config{Name: "c", State: filepath.Join(dir, "state"), Logger: slog.New(slog.DiscardHandler), MinFree: 1}
	for i := range 3 {
		c.Disks = append(c.Disks, filepath.Join(dir, fmt.Sprint("disk", i)))
	}
	return c
}

func TestChunksAreSpread(t *testing.T) {
	s, err := New(config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	on, first := map[string]int{}, map[meta.Hash]string{}
	for round := range 2 {
		for i := range 300 {
			b := fmt.Appendf(nil, "chunk %d", i)
			h := meta.Hash(chunkstore.Sum(b))
			cp, err := s.put(h, b, false, "")
			if err != nil {
				t.Fatal(err)
			}
			if round == 0 {
				on[cp.Disk]++
				first[h] = cp.Disk
			} else if first[h] != cp.Disk {
				t.Fatal("stored again, a chunk went to another disk")
			}
		}
	}
	for d, n := range on {
		if n < 60 {
			t.Errorf("%d of 300 chunks on %s", n, d)
		}
	}
	if len(on) != 3 {
		t.Error(on)
	}
}

func TestScoreFollowsFreeSpace(t *testing.T) {
	n := 0
	for i := range 10000 {
		h := meta.Hash(chunkstore.Sum(fmt.Append(nil, i)))
		if score(h, "a", 300) > score(h, "b", 100) {
			n++
		}
	}
	if n < 7200 || n > 7800 {
		t.Errorf("%d of 10000 on the disk with three quarters of the space", n)
	}
}

func TestDiskNotMounted(t *testing.T) {
	c := config(t)
	open := func() *Server {
		s, err := New(c)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	s := open()
	id := s.disks[1].id
	s.Close()
	if err := os.Rename(c.Disks[1], c.Disks[1]+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(c.Disks[1], 0700); err != nil {
		t.Fatal(err)
	}
	s = open()
	if d := s.disks[1]; d.st != nil || d.err == nil || d.id != id {
		t.Fatal("used an empty folder in place of a disk", d.err)
	}
	if s.disks[0].st == nil || s.disks[2].st == nil {
		t.Fatal("the other disks aren't used")
	}
	if e, _ := os.ReadDir(c.Disks[1]); len(e) != 0 {
		t.Fatal("wrote to it")
	}
	s.Close()
	c.NewDisks = true
	s = open()
	if d := s.disks[1]; d.st == nil || d.id == id {
		t.Fatal("a replaced disk isn't used", d.err)
	}
}

// A disk being drained gets nothing while another can, and a chunk that is
// moved goes to the disk named.
func TestDrainingAndNamedDisks(t *testing.T) {
	s, err := New(config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	drained, to := s.disks[0].id, s.disks[1].id
	s.draining = []string{drained}
	for i := range 100 {
		b := fmt.Appendf(nil, "chunk %d", i)
		h := meta.Hash(chunkstore.Sum(b))
		if cp, err := s.put(h, b, false, ""); err != nil || cp.Disk == drained {
			t.Fatal("on the drained disk", err)
		}
		if cp, err := s.put(h, b, false, to); err != nil || cp.Disk != to {
			t.Fatal("not on the disk named", cp.Disk, err)
		}
	}
	// Better there than not at all.
	s.draining = []string{s.disks[0].id, s.disks[1].id, s.disks[2].id}
	b := []byte("one more")
	if _, err := s.put(meta.Hash(chunkstore.Sum(b)), b, false, ""); err != nil {
		t.Error(err)
	}
	if _, err := s.put(meta.Hash(chunkstore.Sum(b)), b, false, "no such disk"); err == nil {
		t.Error("stored on a disk that there isn't")
	}
}
