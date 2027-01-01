package client

import (
	"slices"
	"testing"
)

func TestCovers(t *testing.T) {
	s := func(off, n int) Span { return Span{Off: int64(off), Data: make([]byte, n)} }
	for _, x := range []struct {
		name  string
		spans []Span
		size  int64
		want  bool
	}{
		{"nothing of nothing", nil, 0, true},
		{"nothing", nil, 1, false},
		{"one", []Span{s(0, 10)}, 10, true},
		{"one too short", []Span{s(0, 9)}, 10, false},
		{"one too late", []Span{s(1, 10)}, 10, false},
		{"in order", []Span{s(0, 4), s(4, 6)}, 10, true},
		{"out of order", []Span{s(4, 6), s(0, 4)}, 10, true},
		{"a gap", []Span{s(5, 5), s(0, 4)}, 10, false},
		{"a gap after the end", []Span{s(0, 10), s(12, 1)}, 10, true},
		{"one within another", []Span{s(0, 10), s(2, 1)}, 10, true},
	} {
		was := slices.Clone(x.spans)
		if got := Covers(x.spans, x.size); got != x.want {
			t.Errorf("%s: %v", x.name, got)
		}
		for k := range was { // they are applied in this order
			if was[k].Off != x.spans[k].Off {
				t.Errorf("%s: the order was changed", x.name)
			}
		}
	}
}
