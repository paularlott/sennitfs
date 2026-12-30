package master

import (
	"errors"
	"testing"
	"time"

	"github.com/paularlott/sennit/internal/meta"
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

// While a server is emptied its chunks have enough copies until there are others,
// so none has too few. What is counted follows the copies as they are made, and
// what is left on the server goes without a wait for the next round.
func TestCountsWhileDraining(t *testing.T) {
	noPulls := func(what, _ string) error {
		if what == "pull" {
			return errors.New("no")
		}
		return nil
	}
	for _, placed := range []bool{false, true} {
		r := newRig(t, 2, 1, 1, 1)
		x := r.term
		if placed {
			for _, s := range []string{"s1", "s2", "s3"} {
				r.tag(s, s+"-d0", "ssd")
			}
			r.must("bucket-update", &meta.UpdateBucket{Name: "files", Groups: groups(t, "2 ssd")})
		}
		h := r.write(20, d1, d2)
		drain := func() meta.Drain {
			s := meta.Status{Repair: x.repairStatus()}
			r.state.View(func(v *meta.View) error {
				for _, y := range v.Servers() {
					s.Servers = append(s.Servers, meta.ServerStatus{Server: *y})
				}
				return nil
			})
			x.balanced(&s)
			return s.Balance.Drains[0]
		}
		round := func() {
			t.Helper()
			if err := x.round(); err != nil {
				t.Fatal(err)
			}
			x.wg.Wait()
		}
		round()
		r.must("server-drain", &meta.DrainServer{ID: "s1", Drain: true})
		if drain().Copied {
			t.Error("copied before anything was")
		}
		r.fail = noPulls
		round()
		if s := x.repairStatus(); s.Under != 0 || s.Leaving != 20 || drain().Copied {
			t.Error("none could be copied:", s.Under, s.Leaving, drain())
		}
		select { // those are for what failed
		case <-x.scan:
		default:
		}
		r.fail = nil
		round()
		if s := x.repairStatus(); s.Under != 0 || s.Leaving != 0 || !drain().Copied {
			t.Error("all were copied:", s.Under, s.Leaving, drain())
		}
		if n := r.count(h); n[d1] != 20 || n[d3] != 20 {
			t.Fatal(n)
		}
		select {
		case <-x.scan:
		default:
			t.Error("the copies on the server wait for the next round")
		}
		round()
		if n := r.count(h); n[d1] != 0 || n[d2] != 20 || n[d3] != 20 {
			t.Fatal(n)
		}

		// One that has too few in truth is counted as that, until it has them.
		r.must("server-drain", &meta.DrainServer{ID: "s1"})
		r.must("copies-lose", &meta.LoseCopies{Copies: []meta.Receipt{{Hash: h[0], Copy: r.chunk(h[0]).Copies[0]}}})
		r.fail = noPulls
		round()
		if s := x.repairStatus(); s.Under != 1 || s.Leaving != 0 {
			t.Error("one has too few:", s.Under, s.Leaving)
		}
		r.fail = nil
		round()
		if s := x.repairStatus(); s.Under != 0 {
			t.Error("it has enough again:", s.Under)
		}
	}
}
