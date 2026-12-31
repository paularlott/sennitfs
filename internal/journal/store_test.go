package journal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

func body(n uint64) []byte { return bytes.Repeat([]byte{byte(n)}, int(n%300)+1) }

func opened(t *testing.T, dir string, every time.Duration) *Store {
	t.Helper()
	s, err := Open(dir, every)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func added(t *testing.T, s *Store, id meta.JournalID, from, to, upto uint64) {
	t.Helper()
	for n := from; n <= to; n++ {
		if err := s.Add(id, n, upto, body(n)); err != nil {
			t.Fatalf("change %d: %v", n, err)
		}
	}
}

func isThere(t *testing.T, s *Store, id meta.JournalID, after, last uint64) {
	t.Helper()
	for at := after; at < last; {
		l, err := s.Read(id, at, 5000)
		if err != nil || len(l) == 0 {
			t.Fatalf("after %d: %d changes, %v", at, len(l), err)
		}
		for _, c := range l {
			if at++; c.N != at || !bytes.Equal(c.Body, body(at)) {
				t.Fatalf("change %d is %d, %d bytes", at, c.N, len(c.Body))
			}
		}
	}
	if l, err := s.Read(id, last, 5000); err != nil || len(l) > 0 {
		t.Fatalf("after the last: %d changes, %v", len(l), err)
	}
}

func TestJournalStore(t *testing.T) {
	dir := t.TempDir()
	s := opened(t, dir, 0)
	id := meta.NewJournalID()
	if err := s.Add(id, 1, 0, body(1)); !errors.Is(err, ErrUnknown) {
		t.Fatal("one that wasn't made:", err)
	}
	if err := s.Create(id); err != nil {
		t.Fatal(err)
	}
	added(t, s, id, 1, 100, 0)
	if err := s.Add(id, 100, 0, body(100)); err != nil {
		t.Error("the same again:", err)
	}
	if s.Add(id, 100, 0, body(7)) == nil || s.Add(id, 102, 0, body(102)) == nil || s.Add(id, 99, 0, body(99)) == nil {
		t.Error("out of order")
	}
	if _, err := s.Read(id, 0, 1); err == nil {
		t.Error("read before it is sealed")
	}
	if st, err := s.Seal(id); err != nil || st != (State{First: 1, Last: 100, Whole: true}) {
		t.Fatal(st, err)
	}
	if err := s.Add(id, 101, 0, body(101)); !errors.Is(err, ErrSealed) {
		t.Error("added to a sealed one:", err)
	}
	isThere(t, s, id, 0, 100)
	isThere(t, s, id, 42, 100)
	s.Close()
	s = opened(t, dir, 0)
	if err := s.Add(id, 101, 0, body(101)); !errors.Is(err, ErrSealed) {
		t.Error("added after a restart:", err)
	}
	if st, err := s.Seal(id); err != nil || st != (State{First: 1, Last: 100, Whole: true}) {
		t.Fatal(st, err)
	}
	isThere(t, s, id, 0, 100)
	if err := s.Drop(id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Seal(id); !errors.Is(err, ErrUnknown) {
		t.Error("after it was deleted:", err)
	}
	s.Close()
	if l, _ := os.ReadDir(dir); len(l) > 0 {
		t.Error("left:", l)
	}
}

// Files with nothing that is needed go, and no others.
func TestJournalSegments(t *testing.T) {
	s := opened(t, t.TempDir(), time.Hour)
	defer s.Close()
	id := meta.NewJournalID()
	if err := s.Create(id); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 1<<20)
	add := func(n, upto uint64) error { return s.Add(id, n, upto, big) }
	for n := uint64(1); n <= 20; n++ {
		if err := add(n, 0); err != nil {
			t.Fatal(err)
		}
	}
	had := s.m[id].all
	if err := add(21, 10); err != nil {
		t.Fatal(err)
	}
	if s.m[id].all >= had {
		t.Error("nothing was deleted")
	}
	n := uint64(22)
	var err error
	for ; err == nil && n < 200; n++ {
		err = add(n, 10)
	}
	if err == nil {
		t.Fatal("it takes any amount")
	}
	st, err := s.Seal(id)
	if err != nil || st.First > 11 || st.Last != n-2 {
		t.Fatal(st, n, err)
	}
	for at := uint64(10); at < st.Last; {
		l, err := s.Read(id, at, 1)
		if err != nil || len(l) != 1 || l[0].N != at+1 || len(l[0].Body) != len(big) {
			t.Fatal(at, len(l), err)
		}
		at++
	}
}

// What a machine that went down can leave.
func TestJournalDamage(t *testing.T) {
	for what, c := range map[string]struct {
		do    func(b []byte) []byte
		last  uint64
		whole bool
	}{
		"cut in the last":   {func(b []byte) []byte { return b[:len(b)-1] }, 9, true}, // which wasn't acknowledged
		"cut in its header": {func(b []byte) []byte { return append(b, 1, 2, 3) }, 10, true},
		"zeros at the end":  {func(b []byte) []byte { return append(b, make([]byte, 100)...) }, 10, false},
		"a bit in the last": {func(b []byte) []byte { b[len(b)-1] ^= 1; return b }, 9, false},
		"a bit in between":  {func(b []byte) []byte { b[header+3] ^= 1; return b }, 1, false},
	} {
		t.Run(what, func(t *testing.T) {
			dir := t.TempDir()
			s, id := opened(t, dir, 0), meta.NewJournalID()
			s.Create(id)
			added(t, s, id, 1, 10, 0)
			s.Close()
			f := filepath.Join(dir, id.String(), name(1))
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(f, c.do(b), 0600)
			s = opened(t, dir, 0)
			defer s.Close()
			st, err := s.Seal(id)
			if err != nil || st.Last != c.last || st.Whole != c.whole {
				t.Fatal(st, err)
			}
			isThere(t, s, id, 0, c.last)
		})
	}
	t.Run("another start of the machine", func(t *testing.T) {
		dir := t.TempDir()
		s, id := opened(t, dir, 0), meta.NewJournalID()
		s.Create(id)
		added(t, s, id, 1, 10, 0)
		s.Close()
		os.WriteFile(filepath.Join(dir, id.String(), "boot"), []byte("another"), 0600)
		s = opened(t, dir, 0)
		defer s.Close()
		if st, err := s.Seal(id); err != nil || st.Last != 10 || st.Whole {
			t.Fatal(st, err)
		}
	})
}

func TestJournalPack(t *testing.T) {
	l := []client.Span{{Off: 7, Data: []byte("abc")}, {Off: 1 << 40, Data: nil}, {Off: 0, Data: body(200)}}
	b := client.PackJournal(-5, l)
	at, got, err := Unpack(b)
	if err != nil || at != -5 || len(got) != 3 {
		t.Fatal(at, got, err)
	}
	for n := range l {
		if got[n].Off != l[n].Off || !bytes.Equal(got[n].Data, l[n].Data) {
			t.Errorf("%d: %+v", n, got[n])
		}
	}
	if _, _, err := Unpack(b[:len(b)-1]); err == nil {
		t.Error("cut off")
	}
}

// Without room nothing is added, and what is there stays good. What is in the file
// goes before that is looked at, or it would never get better.
func TestJournalRoom(t *testing.T) {
	dir := t.TempDir()
	s, id := opened(t, dir, 0), meta.NewJournalID()
	s.Create(id)
	none := errors.New("no room")
	left := int64(2*segment + 1000)
	s.Room = func(n int) error {
		if s.Size()+int64(n) > left {
			return none
		}
		return nil
	}
	b := make([]byte, 1<<20)
	n := uint64(0)
	var err error
	for err == nil {
		if err = s.Add(id, n+1, 0, b); err == nil {
			n++
		}
	}
	if !errors.Is(err, none) || n < 7 || s.Size() > left {
		t.Fatal(n, s.Size(), err)
	}
	if err := s.Add(id, n, 0, b); err != nil {
		t.Fatal("the same one again:", err)
	}
	if err := s.Add(id, n+1, 5, b); err != nil {
		t.Fatal("with the first ones saved:", err)
	}
	s.Close()
	size := s.Size()
	s = opened(t, dir, 0)
	defer s.Close()
	if d := s.Size() - size; d < 0 || d > 100 { // and the note of when the machine started
		t.Fatalf("%d bytes, and %d before", s.Size(), size)
	}
	if st, err := s.Seal(id); err != nil || st.Last != n+1 || !st.Whole {
		t.Fatal(st, err)
	}
	if err := s.Drop(id); err != nil || s.Size() != 0 {
		t.Fatal(s.Size(), err)
	}
}
