package master

import (
	"testing"
	"time"
)

// A new active master must not count the copies of a server as missing that only
// hasn't reported to it yet.
func TestWaitForAllServers(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	x := r.term
	if !x.allHere() {
		t.Fatal("all have reported")
	}
	l := x.live["s2"]
	x.mu.Lock()
	delete(x.live, "s2")
	x.mu.Unlock()
	if x.allHere() {
		t.Fatal("one hasn't reported yet")
	}
	x.mu.Lock()
	x.live["s2"] = l
	x.mu.Unlock()
	if !x.allHere() {
		t.Fatal("it has now")
	}
	x.mu.Lock()
	delete(x.live, "s2")
	x.begun = time.Now().Add(-x.m.cfg.Timing.Up - time.Second)
	x.mu.Unlock()
	if !x.allHere() {
		t.Fatal("nobody waits for ever for one that is down")
	}
}
