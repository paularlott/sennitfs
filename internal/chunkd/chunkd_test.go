package chunkd

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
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
