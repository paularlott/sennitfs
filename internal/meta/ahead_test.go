package meta

import (
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// What is worked out ahead changes nothing until just that is applied, and
// nothing ever if something else is applied instead.
func TestWorkAhead(t *testing.T) {
	open := func() *State {
		s, err := Open(t.TempDir(), 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	a, b := open(), open()
	told := 0
	a.OnChange = func([]Touched) { told++ }
	now := time.Now().UnixNano()
	entry := func(index, epoch uint64, op string, body any) mlog.Entry {
		c := NewCommand(op, body)
		c.Now = now + int64(index)
		return mlog.Entry{Index: index, Epoch: epoch, Data: Encode(c)}
	}
	bucket := func(index, epoch uint64, name string) mlog.Entry {
		return entry(index, epoch, "bucket-create", &CreateBucket{Name: name, Copies: 1})
	}
	digest := func(s *State) string {
		_, sum, err := s.Digest()
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	ahead := func(es ...mlog.Entry) {
		t.Helper()
		was, n := digest(a), told
		if err := a.WorkAhead(es); err != nil {
			t.Fatal(err)
		}
		if digest(a) != was || told != n {
			t.Fatal("it is seen before it counts")
		}
	}
	apply := func(es ...mlog.Entry) {
		t.Helper()
		x, err := a.Apply(es)
		if err != nil {
			t.Fatal(err)
		}
		y, err := b.Apply(es)
		if err != nil {
			t.Fatal(err)
		}
		if string(Encode(x)) != string(Encode(y)) || digest(a) != digest(b) || a.Applied() != b.Applied() {
			t.Fatalf("after %d it isn't as without working ahead", es[0].Index)
		}
	}
	apply(entry(1, 1, "init", &Init{ChunkSize: 1 << 20}))
	one := bucket(2, 1, "one")
	ahead(one)
	apply(one)
	// Another entry took its place in a later epoch.
	ahead(bucket(3, 1, "never"))
	apply(bucket(3, 2, "two"))
	// Only the first of them counts yet, and the rest is worked on once more.
	l := []mlog.Entry{bucket(4, 2, "three"), bucket(5, 2, "four"), bucket(6, 2, "one")}
	ahead(l...)
	apply(l[0])
	ahead(l[1:]...)
	apply(l[1:]...)
	// It was worked on before what comes before it was applied.
	x, y := bucket(7, 2, "five"), bucket(8, 2, "six")
	ahead(y)
	apply(x)
	apply(y)
	a.View(func(v *View) error {
		names := ""
		for _, b := range v.Buckets() {
			names += b.Name + " "
		}
		if names != "five four one six three two " {
			t.Error(names)
		}
		return nil
	})
	ahead(bucket(9, 2, "left over when it is closed"))
}
