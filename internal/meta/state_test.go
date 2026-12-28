package meta

import (
	"bytes"
	"testing"

	"github.com/paularlott/sennit/internal/mlog"
)

func entry(i uint64, op string, body any) mlog.Entry {
	c := NewCommand(op, body)
	c.Now = int64(i)
	return mlog.Entry{Index: i, Epoch: 64, Data: Encode(c)}
}

// Without a log of its own, the state after a crash is one it had before, whole:
// applying the entries since again gives the same.
func TestCrash(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var all []mlog.Entry
	for i := uint64(1); i <= 300; i++ {
		e := entry(i, "session-open", &OpenSession{Gateway: string(rune('a' + i%20)), Kind: "test"})
		if i == 1 {
			e = entry(i, "init", &Init{ChunkSize: 1 << 20})
		}
		all = append(all, e)
	}
	apply := func(s *State, to int) {
		t.Helper()
		for at := int(s.Applied().Index); at < to; at++ {
			if _, err := s.Apply(all[at : at+1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	apply(s, 200)
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	apply(s, 300)
	_, want, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}
	// What is on the disk now, with the rest only in memory.
	left := t.TempDir()
	if err := s.db.Checkpoint(left + "/state-1"); err != nil {
		t.Fatal(err)
	}
	var snap bytes.Buffer
	if err := s.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(left, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if at := s.Applied().Index; at != 200 {
		t.Fatalf("after a crash the state is at %d, not 200", at)
	}
	apply(s, 300)
	if _, got, _ := s.Digest(); got != want {
		t.Fatal("applying the rest again gave something else")
	}
	n, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if err := n.Restore(&snap); err != nil {
		t.Fatal(err)
	}
	if at, got, _ := n.Digest(); got != want || at.Index != 300 || n.Applied() != at {
		t.Fatalf("the copy differs, at %v", at)
	}
}
