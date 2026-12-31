package chunkd

import (
	"slices"
	"testing"
	"time"
)

func TestMeter(t *testing.T) {
	var m meter
	at := time.Unix(1000, 0)
	for _, x := range []struct {
		after time.Duration
		a, b  uint64
		want  []float64
	}{
		{0, 500, 9, []float64{0, 0}}, // what was before isn't known
		{time.Second, 600, 9, []float64{0, 0}},
		{4 * time.Second, 1000, 9, []float64{100, 0}}, // of 5 s
		{2 * time.Second, 9000, 9, []float64{100, 0}}, // too soon
		{3 * time.Second, 2000, 19, []float64{200, 2}},
		{5 * time.Second, 50, 19, []float64{10, 0}}, // the disk was opened again
		{5 * time.Second, 50, 19, []float64{0, 0}},
	} {
		at = at.Add(x.after)
		if got := m.add(at, x.a, x.b); !slices.Equal(got, x.want) {
			t.Errorf("%d, %d: %v, not %v", x.a, x.b, got, x.want)
		}
	}
}
