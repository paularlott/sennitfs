package master

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

func TestSources(t *testing.T) {
	first := map[string]int{}
	for range 300 {
		l := []meta.Address{{ID: "a", Addr: "10.0.0.1:7700"}, {ID: "b", Addr: "10.0.0.2:7700"}, {ID: "c", Addr: "10.0.0.3:7700"}}
		sources(l, "10.0.0.2")
		if len(l) != 3 || l[2].ID != "b" {
			t.Fatal(l)
		}
		first[l[0].ID]++
		one := l[2:]
		if sources(one, "10.0.0.2"); one[0].ID != "b" {
			t.Fatal("the only one has to do")
		}
		sources(l, "")
		first["any "+l[0].ID]++
	}
	for _, id := range []string{"a", "c", "any a", "any b", "any c"} {
		if first[id] < 50 {
			t.Error(id, "was first", first[id], "times of 300")
		}
	}
}

func TestWrote(t *testing.T) {
	x := &term{hosts: map[uint64]string{}, late: newLate(1), jobs: map[meta.Hash]bool{}}
	x.wrote(7, "h7")
	x.wrote(0, "h0")
	x.short([]meta.Short{{Hash: meta.Hash{1}, Session: 7}, {Hash: meta.Hash{2}, Session: 8}, {Hash: meta.Hash{3}}})
	for i, want := range []string{"h7", "", ""} {
		if got := x.late.todo[i].host; got != want {
			t.Errorf("%d: %q, not %q", i, got, want)
		}
	}
	for i := range uint64(20_000) {
		x.wrote(i+10, "h")
	}
	if len(x.hosts) > 10_000 {
		t.Error(len(x.hosts))
	}
}
