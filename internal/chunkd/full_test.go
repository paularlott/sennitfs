package chunkd

import (
	"fmt"
	"testing"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

// Full disks are named as such, so that nobody waits as for a server that is
// away. What is there can still be read and deleted.
func TestFullDisks(t *testing.T) {
	c := config(t)
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	sum := func(i int) ([]byte, meta.Hash) {
		b := fmt.Appendf(nil, "chunk %d", i)
		return b, meta.Hash(chunkstore.Sum(b))
	}
	b, h := sum(1)
	was, err := s.put(h, b, false, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	c.MinFree = 1 << 60 // no disk has that
	if s, err = New(c); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b2, h2 := sum(2)
	if _, err := s.put(h2, b2, false, ""); meta.CodeOf(err) != meta.Full {
		t.Fatal("a chunk:", err)
	}
	if _, err := s.put(h2, b2, false, was.Disk); meta.CodeOf(err) != meta.Full {
		t.Fatal("a chunk for one disk:", err)
	}
	if err := s.newJournal(meta.NewJournalID()); meta.CodeOf(err) != meta.Full {
		t.Fatal("a journal:", err)
	}
	for _, d := range s.disks {
		if d.use(func(st chunkstore.Store) error {
			if st.ID() != was.Disk {
				return nil
			}
			got, err := st.Get(h)
			if err != nil || string(got) != string(b) {
				t.Errorf("reads %q, %v", got, err)
			}
			return err
		}) != nil {
			t.Error("a full disk was taken for a broken one")
		}
	}
}
