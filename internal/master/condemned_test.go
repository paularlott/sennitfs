package master

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// BenchmarkPlanCondemned is what a new plan for evening out takes while a
// million copies wait to be deleted, as after a large bucket was removed.
//
//	go test ./internal/master -run '^$' -bench PlanCondemned -benchtime 5x
func BenchmarkPlanCondemned(b *testing.B) {
	r := newRig(b, 2, 1, 1)
	for k := range 1000 {
		var l []meta.Receipt
		for i := range 1000 {
			c := meta.Copy{Server: "s1", Disk: "s1-d0"}
			binary.BigEndian.PutUint64(c.Stamp[:], uint64(k*1000+i))
			var h meta.Hash
			copy(h[:], c.Stamp[:])
			l = append(l, meta.Receipt{Hash: h, Copy: c})
		}
		r.must("condemn-leftovers", &meta.CondemnLeftovers{Copies: l})
	}
	r.term.live["s1"].seen = time.Now() // filling it takes a while
	p, err := r.term.places()
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		r.term.planFrom(p)
	}
}
