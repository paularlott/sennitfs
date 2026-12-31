package chunkd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/journal"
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

// Journals leave the same room as chunks do, those that are there already as
// well. What they took is kept, and with what is saved of them they go on.
func TestJournalsLeaveRoom(t *testing.T) {
	const limit = 40 << 20
	c := config(t)
	c.Disks = c.Disks[:1]
	c.Limits = []uint64{limit}
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	chunk := []byte("a chunk")
	h := meta.Hash(chunkstore.Sum(chunk))
	was, err := s.put(h, chunk, false, "")
	if err != nil {
		t.Fatal(err)
	}
	ids := []meta.JournalID{meta.NewJournalID(), meta.NewJournalID()}
	for _, id := range ids {
		if err := s.newJournal(id); err != nil {
			t.Fatal(err)
		}
	}
	size := func() (n int64) {
		filepath.WalkDir(journalsIn(c.Disks[0]), func(_ string, d os.DirEntry, _ error) error {
			if fi, err := d.Info(); err == nil && !d.IsDir() {
				n += fi.Size()
			}
			return nil
		})
		return n
	}
	b := make([]byte, 1<<20)
	last := []uint64{0, 0}
	add := func(k int, upto uint64) error {
		err := s.addJournal(ids[k], last[k]+1, upto, b)
		if err == nil {
			last[k]++
		}
		return err
	}
	for k := 0; err == nil; k = 1 - k {
		if err = add(k, 0); size() > limit {
			t.Fatal("journals went over the limit")
		}
	}
	if meta.CodeOf(err) != meta.Full {
		t.Fatal("refused with", err)
	}
	if n := size(); n < limit/2 {
		t.Fatal("refused with only", n)
	}
	if err := s.addJournal(ids[0], last[0], 0, b); err != nil {
		t.Fatal("what is there already:", err)
	}
	if err := s.newJournal(meta.NewJournalID()); meta.CodeOf(err) != meta.Full {
		t.Fatal("another journal:", err)
	}
	if err := s.disks[0].use(func(st chunkstore.Store) error {
		return errors.Join(st.Delete(h, chunkstore.Stamp(was.Stamp)), st.Reclaim(t.Context()))
	}); err != nil {
		t.Fatal("deleting:", err)
	}
	time.Sleep(600 * time.Millisecond) // how long what is known of free space counts
	if err := add(0, last[0]); err != nil {
		t.Fatal("with most of it saved:", err)
	}
	for err = nil; err == nil; {
		err = add(1, 0)
	}
	s.Close()
	if s, err = New(c); err != nil {
		t.Fatal(err)
	}
	if err := s.newJournal(meta.NewJournalID()); meta.CodeOf(err) != meta.Full {
		t.Fatal("after a start they don't count:", err)
	}
	for k, id := range ids {
		if err := s.inJournals(func(j *journal.Store) error {
			st, err := j.Seal(id)
			if err == nil && (st.Last != last[k] || !st.Whole) {
				t.Errorf("%+v, and %d were taken", st, last[k])
			}
			return errors.Join(err, j.Drop(id))
		}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(600 * time.Millisecond)
	if err := s.newJournal(meta.NewJournalID()); err != nil {
		t.Fatal("with them gone:", err)
	}
}
