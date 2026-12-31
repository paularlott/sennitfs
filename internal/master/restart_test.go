package master

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

// A chunk server that was restarted counts as having its copies for repair, also
// before they were compared with the records. Each round compares: what is missing
// is off the records after the first one, which asks for the next at once, and
// nothing else is copied.
func TestRepairAfterRestart(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	h := r.write(20, diskKey{"s1", "s1-d0"}, diskKey{"s2", "s2-d0"})
	restart := func() {
		r.term.mu.Lock()
		defer r.term.mu.Unlock()
		r.term.live["s2"].checked = false
	}
	round := func() {
		if err := r.term.round(); err != nil {
			t.Fatal(err)
		}
		r.term.wg.Wait()
	}
	restart()
	round()
	if r.pulls != 0 {
		t.Fatalf("%d copies were made after a restart that lost nothing", r.pulls)
	}
	if !r.term.live["s2"].checked {
		t.Fatal("it isn't checked after a round")
	}
	restart()
	r.mu.Lock()
	n := 0
	for s := range r.stored[diskKey{"s2", "s2-d0"}] {
		if n++; n <= 3 {
			delete(r.stored[diskKey{"s2", "s2-d0"}], s)
		}
	}
	r.mu.Unlock()
	for len(r.term.scan) > 0 {
		<-r.term.scan
	}
	round()
	if len(r.term.scan) == 0 {
		t.Error("the next round isn't asked for")
	}
	round()
	if r.pulls != 3 {
		t.Errorf("%d copies were made for 3 that were lost", r.pulls)
	}
	for _, x := range h {
		if c := r.chunk(x); !func() bool {
			for _, y := range c.Copies {
				if r.stored[diskKey{y.Server, y.Disk}][y.Stamp] != x {
					return false
				}
			}
			return len(c.Copies) == 2
		}() {
			t.Errorf("%s has the copies %v", x, []meta.Copy(c.Copies))
		}
	}
}
