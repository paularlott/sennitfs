package meta

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/cockroachdb/pebble/v2"
)

// getNew must answer as get does wherever a key is: in this entry, those of the
// same batch, memory, or tables of any level.
func TestGetNew(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key := func(n int) []byte { return chunkKey(num64(n)) }
	val := func(what string, n int) []byte { return []byte(fmt.Sprint(what, n)) }
	const most = 3000
	set := func(from int, what string) {
		for n := from; n < most; n += 7 {
			s.db.Set(key(n), val(what, n), pebble.NoSync)
		}
	}
	set(0, "last")
	if err := s.db.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Compact(t.Context(), []byte{0}, []byte{255}, false); err != nil {
		t.Fatal(err)
	}
	if m := s.db.Metrics(); m.Levels[6].TablesCount == 0 {
		t.Fatal("nothing is in the last level")
	}
	set(1, "first")
	for n := 0; n < most; n += 21 { // of those in the last level
		s.db.Delete(key(n), pebble.NoSync)
	}
	if err := s.db.Flush(); err != nil {
		t.Fatal(err)
	}
	set(2, "memory")
	b := s.db.NewIndexedBatch()
	defer b.Close()
	for n := 3; n < most; n += 7 {
		b.Set(key(n), val("batch", n), nil)
	}
	for n := 2; n < most; n += 14 {
		b.Delete(key(n), nil)
	}
	x := &tx{b: b, dirty: map[string][]byte{string(key(4)): val("entry", 4), string(key(0)): nil}}
	there := 0
	for n := range most {
		v, ok := x.get(key(n))
		w, also := x.getNew(key(n))
		if ok != also || !bytes.Equal(v, w) {
			t.Fatalf("key %d: get says %q %v, getNew %q %v", n, v, ok, w, also)
		}
		if ok {
			there++
		}
	}
	if there < most/3 || there > most*2/3 {
		t.Fatal(there, "of", most, "are there")
	}
}

func num64(n int) (h Hash) {
	copy(h[:], be8(uint64(n)*0x9e3779b97f4a7c15))
	copy(h[8:], be8(uint64(n)))
	return h
}
