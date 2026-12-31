package mlog

import (
	"math"
	"testing"
)

// After the highest epoch there is none, rather than the first again.
func TestEpochsEnd(t *testing.T) {
	n := &Node{}
	n.hs.Number = 3
	for _, e := range []uint64{0, 1, 65538, 1 << 40, math.MaxUint64 - 2*epochSlots} {
		if x := n.nextEpoch(e); x <= e || x%epochSlots != 3 {
			t.Errorf("after %d comes %d", e, x)
		}
	}
	for _, e := range []uint64{math.MaxUint64, math.MaxUint64 - epochSlots + 1} {
		if x := n.nextEpoch(e); x > e {
			t.Errorf("after %d comes %d: Activate has to refuse it", e, x)
		}
	}
}
