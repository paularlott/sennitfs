package meta

import (
	"bytes"
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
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

// Who the masters are is part of the state, and goes along with a copy of it.
func TestSetInState(t *testing.T) {
	open := func() *State {
		s, err := Open(t.TempDir(), 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	a, b := open(), open()
	if at, d, err := a.Set(); err != nil || d != nil || at.Index != 0 {
		t.Fatal(at, d, err)
	}
	r, err := a.Apply([]mlog.Entry{{Index: 1, Epoch: 64, Set: true, Data: []byte("m1")}, {Index: 2, Epoch: 65, Set: true, Data: []byte("m1 m2")}, {Index: 3, Epoch: 65}})
	if err != nil || len(r) != 3 {
		t.Fatal(r, err)
	}
	var snap bytes.Buffer
	if err := a.Snapshot(&snap); err != nil {
		t.Fatal(err)
	}
	if err := b.Restore(&snap); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*State{a, b} {
		if at, d, err := s.Set(); err != nil || string(d) != "m1 m2" || at != (mlog.Position{Epoch: 65, Index: 2}) {
			t.Fatal(at, string(d), err)
		}
	}
}
