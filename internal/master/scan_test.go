package master

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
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

// A server was started again with another disk, and then something arrives that it
// sent before. Its new disk stays known, or all on it would be copied again.
func TestHelloLate(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	x := r.term
	now := time.Now().UnixNano()
	hello := func(run, disk string, clock int64) error {
		x.mu.Lock()
		rec := x.live["s2"].hello.Server
		x.mu.Unlock()
		rec.Disks = []meta.Disk{{ID: disk}}
		_, err := x.hello(t.Context(), &wire.Hello{Instance: run, Server: rec, Clock: clock})
		return err
	}
	is := func(run, disk string) {
		t.Helper()
		x.mu.Lock()
		l := x.live["s2"].hello
		x.mu.Unlock()
		var rec *meta.Server
		r.state.View(func(v *meta.View) error {
			for _, s := range v.Servers() {
				if s.ID == "s2" {
					rec = s
				}
			}
			return nil
		})
		if l.Instance != run || l.Server.Disks[0].ID != disk || rec.Disks[0].ID != disk {
			t.Errorf("it is run %s with disk %s, and %s in the state, not %s with %s", l.Instance, l.Server.Disks[0].ID, rec.Disks[0].ID, run, disk)
		}
	}
	for _, h := range []struct {
		run, disk string
		clock     int64
		ok        bool
		then      string
	}{{"one", "old", now, true, "one old"}, {"two", "new", now + 5, true, "two new"}, {"one", "old", now + 3, false, "two new"}, {"two", "new", now + 9, true, "two new"}} {
		if err := hello(h.run, h.disk, h.clock); (err == nil) != h.ok {
			t.Errorf("%s at %d: %v", h.run, h.clock-now, err)
		}
		run, disk, _ := strings.Cut(h.then, " ")
		is(run, disk)
	}
	// The older one is being taken in already when the newer one comes.
	own, began, goOn := x.own, make(chan struct{}), make(chan struct{})
	x.own = func(ctx context.Context, op string, body, out any) error {
		if p, ok := body.(*meta.PutServer); ok && len(p.Server.Disks) > 0 && p.Server.Disks[0].ID == "older" {
			close(began)
			<-goOn
		}
		return own(ctx, op, body, out)
	}
	done := make(chan error, 2)
	go func() { done <- hello("two", "older", now+10) }()
	<-began
	newer := make(chan error, 1)
	go func() { newer <- hello("three", "newer", now+20) }()
	select {
	case err := <-newer:
		t.Error("it didn't wait for the older one: ", err)
		newer <- err
	case <-time.After(200 * time.Millisecond):
	}
	// Another server doesn't wait for this one.
	x.mu.Lock()
	other := x.live["s1"].hello
	x.mu.Unlock()
	if _, err := x.hello(t.Context(), &other); err != nil {
		t.Error(err)
	}
	// Nor does one wait for ever whose sender has given up.
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := x.hello(short, &wire.Hello{Instance: "four", Server: meta.Server{ID: "s2", Machine: "x"}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	close(goOn)
	if err := errors.Join(<-done, <-newer); err != nil {
		t.Error(err)
	}
	is("three", "newer")
	// Started again with its clock set back: it waits until the run before is over.
	x.mu.Lock()
	x.live["s2"].seen = time.Now().Add(-x.m.cfg.Timing.Up)
	x.mu.Unlock()
	if err := hello("five", "new", now-int64(time.Hour)); err != nil {
		t.Error(err)
	}
	is("five", "new")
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

// The chunks of a deleted bucket are left as they are until its files are purged:
// taking the second copy away first would read each of them for nothing.
func TestDeletedBucketIsLeftAlone(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	h := r.write(5, d1, d2)
	shared := r.write(1, d1, d2)[0]
	r.must("bucket-create", &meta.CreateBucket{Name: "other", Copies: 2})
	r.must("put-object", &meta.PutObject{Bucket: "other", Path: "x", Pieces: []meta.Piece{{Hash: shared, Size: piece}}, Size: piece, Ticket: time.Now().UnixNano()})
	for _, x := range append(h, shared) {
		r.must("remove", &meta.Remove{Parent: r.bucket.Root, Name: x.String()})
	}
	r.must("bucket-delete", &meta.DeleteBucket{Name: "files"})
	if err := r.term.round(); err != nil {
		t.Fatal(err)
	}
	r.term.wg.Wait()
	if s := r.term.repairStatus(); s.Over != 0 || s.Under != 0 || s.Unused != 5 {
		t.Error("too many, too few, unused:", s.Over, s.Under, s.Unused)
	}
	if r.condemned() != 0 || slices.ContainsFunc(r.ordered, func(s string) bool { return strings.HasPrefix(s, "verify") }) {
		t.Error("read or taken away:", r.condemned(), r.ordered)
	}
}

// In maintenance nothing is copied for what is down, however long that is, and
// once it is over that is made up for. What was written is saved without it.
func TestMaintenance(t *testing.T) {
	for what, down := range map[string]func(r *rig){
		"a server": func(r *rig) { r.term.live["s1"].seen = time.Now().Add(-time.Hour) },
		"a disk": func(r *rig) {
			r.term.live["s1"].hello.Disks = []meta.DiskStatus{{ID: "s1-d0", Path: "/s1-d0", Error: "pulled out"}}
			r.term.m.cfg.Timing.DownWait = 250 * time.Millisecond
		},
	} {
		t.Run(what, func(t *testing.T) {
			r := newRig(t, 2, 1, 1, 1)
			h := r.write(20, d1, d2)
			round := func() {
				t.Helper()
				for id, l := range r.term.live {
					if what == "a disk" || id != "s1" {
						l.seen = time.Now()
					}
				}
				if err := r.term.round(); err != nil {
					t.Fatal(err)
				}
				r.term.wg.Wait()
				time.Sleep(300 * time.Millisecond)
			}
			r.must("maintenance", &meta.SetMaintenance{On: true})
			down(r)
			for range 3 {
				round()
			}
			if n := r.count(h); r.pulls != 0 || n[d3] != 0 {
				t.Error("copied in maintenance:", r.pulls, n)
			}
			p, err := r.term.places()
			if err != nil {
				t.Fatal(err)
			}
			if s := p.servers["s1"]; what == "a server" && (s.where != away || !r.term.missed(s)) {
				t.Error("saving waits for it", s.where)
			}
			r.must("maintenance", &meta.SetMaintenance{})
			for range 3 {
				round()
			}
			if n := r.count(h); n[d3] != 20 {
				t.Error("not made up for:", n)
			}
		})
	}
}
