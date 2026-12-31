package master

import (
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// A copy that repair had made, or found on a disk, is recorded only with a
// receipt of the chunk server that it is to be on. Another part may have that
// server's address.
func TestRepairNeedsReceipts(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	h := r.write(1, diskKey{"s1", "s1-d0"}, diskKey{"s2", "s2-d0"})[0]
	var found meta.Copy
	for _, c := range r.chunk(h).Copies {
		if c.Server == "s2" {
			found = c
		}
	}
	r.must("copies-lose", &meta.LoseCopies{Copies: []meta.Receipt{{Hash: h, Copy: found}}})
	p, err := r.term.places()
	if err != nil {
		t.Fatal(err)
	}
	r.poses = "s1" // which has a copy, so nothing is copied to it
	r.term.repair(h)
	if r.term.adopt(p, h, []meta.Copy{found}) {
		t.Error("a copy was recorded because another than its server said it is good")
	}
	from, to := r.term.lacks(p, r.chunk(h), needs{n: 2})
	if m := r.term.fetch(p, lateChunk{h: h}, from, to); len(m.l) != 0 || !m.failed {
		t.Errorf("a late copy was taken: %+v", m)
	}
	if l := r.chunk(h).Copies; len(l) != 1 {
		t.Fatalf("recorded without a receipt: %+v", l)
	}
	r.poses = ""
	if !r.term.adopt(p, h, []meta.Copy{found}) || len(r.chunk(h).Copies) != 2 {
		t.Error("with a receipt it isn't recorded")
	}
}

// BenchmarkReceipt is what looking at one takes.
func BenchmarkReceipt(b *testing.B) {
	m := &Master{}
	m.cfg.Keys = wire.Ring{wire.NewClusterKey()}
	m.cfg.Timing.DeleteWait = time.Hour
	r := meta.Receipt{Hash: meta.Hash{1}, Copy: meta.Copy{Server: "node1", Disk: "6d1b2c1e-5d5c-4c54-9a53-000000000001"}, Size: 20000, At: time.Now().UnixNano()}
	r.Prove(m.cfg.Keys[0].Derive(meta.ReceiptPurpose("node1")))
	b.ReportAllocs()
	for b.Loop() {
		if !m.proved(&r) {
			b.Fatal("it isn't good")
		}
	}
}
