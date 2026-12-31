package meta

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var lifeSeen atomic.Int64 // how many went in all tests

func init() { lifeItems = 3 } // so that some are left for the next time

// pass goes through the bucket as the active master does, with batches of a size.
func (x *snapState) pass(batch int) (deleted int) {
	x.t.Helper()
	var w *LifeWalk
	x.view(func(v *View) {
		if l := v.LifeToday(x.now()); len(l) == 1 {
			w = l[0]
		}
	})
	if w == nil {
		x.t.Fatal("no bucket has anything to do today")
	}
	last := 0
	for more := true; more; {
		var items []LifeItem
		err := x.s.View(func(v *View) (err error) { items, more, err = v.LifeNext(w, x.now(), last); return err })
		if e, ok := err.(*Error); ok && e.Code == Unfilled {
			x.fill(e.Ino)
			more = true
			continue
		} else if err != nil {
			x.t.Fatal(err)
		}
		last = 0
		for l := range slices.Chunk(items, batch) {
			var out Expired
			x.must("expire", &Expire{Bucket: w.Bucket, Items: l}, &out)
			last += out.Deleted
		}
		deleted += last
	}
	x.must("lifecycle-done", w.Done(), nil)
	lifeSeen.Add(int64(deleted))
	x.view(func(v *View) {
		if len(v.LifeToday(x.now())) > 0 {
			x.t.Fatal("not done")
		}
	})
	return deleted
}

// noon goes on to about the middle of a day, so that none ends meanwhile.
func (x *snapState) noon(days int) {
	x.ahead += time.Duration(days) * 24 * time.Hour
	if at := x.now() % day; at < day/2 || at > day/4*3 {
		x.ahead += time.Duration((day + day/2 - at) % day)
	}
}

// after so many days, at the midnight that follows: said in another way than the
// state has it.
func daysOver(since int64, days uint32, now int64) bool {
	end := time.Unix(0, since).UTC().AddDate(0, 0, int(days))
	midnight := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	if midnight.Before(end) {
		midnight = midnight.AddDate(0, 0, 1)
	}
	return !time.Unix(0, now).UTC().Before(midnight)
}

func (v *aver) takenBy(r LifeRule, p string) bool {
	if r.Off || !strings.HasPrefix(p, r.Prefix) {
		return false
	}
	if v.marker {
		return len(r.Tags) == 0 && r.Min == 0 && r.Max == 0
	}
	if r.Min > 10 || r.Max != 0 && r.Max <= 10 {
		return false
	}
	for k, t := range r.Tags {
		if !strings.Contains(";"+v.tags, ";"+k+"="+t+";") {
			return false
		}
	}
	return true
}

// life sets some rules, lets some days pass and has the model do what they say.
func (x *versState) life() {
	x.t.Helper()
	r := x.r
	var rules []LifeRule
	for n := range 1 + r.IntN(3) {
		q := LifeRule{ID: fmt.Sprint(n), Off: r.IntN(6) == 0, Prefix: []string{"", "d", "d/", "e/f", "zz"}[r.IntN(5)]}
		switch r.IntN(4) {
		case 0:
			q.Days = uint32(1 + r.IntN(4))
		case 1:
			q.Date = (x.now()/day + int64(r.IntN(5))) * day
		case 2:
			q.Markers = true
		}
		if r.IntN(2) == 0 || q.Days == 0 && q.Date == 0 && !q.Markers {
			q.OldDays, q.OldKeep = uint32(1+r.IntN(4)), uint32(r.IntN(3))
		}
		if !q.Markers && r.IntN(3) == 0 {
			q.Tags = map[string]string{"k": fmt.Sprint(r.IntN(3))}
		}
		if !q.Markers && r.IntN(3) == 0 {
			q.Min = uint64(9 + r.IntN(3))
			q.Max = q.Min + 1 + uint64(r.IntN(2))
		}
		rules = append(rules, q)
	}
	x.must("bucket-lifecycle", &SetLifecycle{Bucket: "demo", Rules: rules}, nil)
	x.noon(r.IntN(4))
	x.pass(1 + r.IntN(5))

	now := x.now()
	any := func(fn func(q LifeRule) bool) bool { return slices.ContainsFunc(rules, fn) }
	for p, a := range x.paths {
		if v := a.cur; v != nil && !v.locked(now) && any(func(q LifeRule) bool {
			born := v.made
			if v.null {
				born = v.ctime
			}
			return v.takenBy(q, p) && (q.Days > 0 && daysOver(born, q.Days, now) || q.Date > 0 && q.Date <= now)
		}) {
			g := Gone{Version: NullVersion, Marker: true}
			if !x.suspended {
				g.Version = "" // compare finds it
			}
			x.deleted(p, g)
			// Those have just been made, so no days are over. "" is told by compare.
		}
		var stay []*aver
		newer := 0
		for n, v := range a.old {
			var gone bool
			if n == 0 && a.cur == nil && v.marker {
				gone = len(a.old) == 1 && any(func(q LifeRule) bool {
					return v.takenBy(q, p) && (q.Markers || q.Days > 0 && daysOver(v.since, q.Days, now))
				})
			} else {
				gone = !v.locked(now) && any(func(q LifeRule) bool {
					return v.takenBy(q, p) && q.OldDays > 0 && newer >= int(q.OldKeep) && daysOver(v.since, q.OldDays, now)
				})
			}
			if !gone {
				stay = append(stay, v)
			}
			if !v.marker {
				newer++
			}
		}
		a.old = stay
	}
	if r.IntN(2) == 0 {
		x.must("bucket-lifecycle", &SetLifecycle{Bucket: "demo"}, nil)
	}
}

func TestLifecycleRules(t *testing.T) {
	x := newSnapState(t)
	for n, bad := range [][]LifeRule{
		{{}}, {{Days: 1, Date: day}}, {{Days: 1, Markers: true}}, {{Date: day + 1}}, {{Date: -day}}, {{OldKeep: 1, Days: 1}}, {{OldDays: 1, OldKeep: 101}},
		{{Days: MaxLifeDays + 1}}, {{Days: 1, Min: 5, Max: 5}}, {{Uploads: 1, Tags: map[string]string{"a": ""}}}, {{Markers: true, Min: 1}},
		{{Days: 1, Tags: map[string]string{"": ""}}}, {{ID: "a", Days: 1}, {ID: "a", Days: 2}}, {{ID: strings.Repeat("x", 256), Days: 1}},
		{{Days: 1, Prefix: strings.Repeat("x", 1025)}}, make([]LifeRule, MaxLifeRules+1),
	} {
		if c := x.do("bucket-lifecycle", &SetLifecycle{Bucket: "demo", Rules: bad}, nil); c != Invalid {
			t.Errorf("%d: %q", n, c)
		}
	}
	long := []LifeRule{}
	for n := range 400 {
		long = append(long, LifeRule{ID: fmt.Sprint(n), Days: 1, Prefix: strings.Repeat("x", 1000)})
	}
	if c := x.do("bucket-lifecycle", &SetLifecycle{Bucket: "demo", Rules: long}, nil); c != TooBig {
		t.Errorf("%q", c)
	}
	if c := x.do("bucket-lifecycle", &SetLifecycle{Bucket: "none"}, nil); c != NoBucket {
		t.Errorf("%q", c)
	}

	// The day ends at midnight, and not before.
	at := time.Date(2026, 3, 1, 0, 0, 1, 0, time.UTC).UnixNano()
	if passed(at, 1, at+2*day-int64(2*time.Second)) || !passed(at, 1, at+2*day-int64(time.Second)) || passed(at-int64(time.Second), 1, at+day-int64(2*time.Second)) || !passed(at-int64(time.Second), 1, at+day-int64(time.Second)) {
		t.Error("a day ends at another time")
	}
}

// A bucket without versions: objects go, uploads are given up, and what isn't an
// object, or is in a snapshot, stays.
func TestLifecycleWithoutVersions(t *testing.T) {
	x := &versState{snapState: newSnapState(t)}
	x.noon(3)
	put := func(p string, tags map[string]string) {
		x.last++
		h, rec := x.stored(x.last)
		x.must("put-object", &PutObject{Bucket: "demo", Path: p, Pieces: []Piece{{Hash: h, Size: 10}}, Size: 10, Receipts: rec, Ticket: x.now(), ETag: "e", Tags: tags}, nil)
	}
	for n := range 7 {
		put(fmt.Sprintf("logs/%d/x", n), nil)
	}
	put("logs/kept", map[string]string{"keep": "no"})
	put("other", nil)
	x.must("make", &Make{Parent: x.b.Root, Name: "logsfolder", Kind: Dir, Mode: 0o755}, nil)
	x.must("make", &Make{Parent: x.b.Root, Name: "logslink", Kind: Symlink, Target: "other"}, nil)
	x.must("snapshot", &TakeSnapshot{Bucket: "demo", Name: "s"}, nil)
	x.must("upload-start", &StartUpload{ID: "u1", Bucket: "demo", Path: "logs/up"}, nil)
	x.must("upload-start", &StartUpload{ID: "u2", Bucket: "demo", Path: "up"}, nil)
	x.must("bucket-lifecycle", &SetLifecycle{Bucket: "demo", Rules: []LifeRule{{Prefix: "logs", Days: 2, Uploads: 3}, {Prefix: ".snapshots/", Date: day}, {Prefix: ".snapshots/s/oth", Days: 1}}}, nil)
	if n := x.pass(100); n != 0 {
		t.Errorf("%d deleted on the first day", n)
	}
	x.noon(1)
	if n := x.pass(100); n != 0 {
		t.Errorf("%d deleted after a day", n)
	}
	// Changed on a mount it is as new. Tags make no difference.
	i, _ := x.ino("logs/3/x")
	mode := uint32(0o600)
	x.must("setattr", &SetAttr{Ino: i.Ino, Attrs: Attrs{Mode: &mode}}, nil)
	x.must("mark-object", &MarkObject{Bucket: "demo", Path: "logs/kept", SetTags: true, Tags: map[string]string{"a": "b"}}, nil)
	x.noon(1)
	if n := x.pass(100); n != 0 {
		t.Errorf("%d deleted before the second midnight after", n)
	}
	x.noon(1)
	if n := x.pass(3); n != 7 {
		t.Errorf("%d deleted after two days", n)
	}
	x.noon(1)
	if n := x.pass(3); n != 2 { // the changed one and the upload
		t.Errorf("%d deleted after three days", n)
	}
	x.check()
	got := x.tree(x.b.Root)
	if len(got) != 3 || got["other"] == "" || got["logsfolder"] == "" || got["logslink"] == "" {
		t.Errorf("left: %v", got)
	}
	x.view(func(v *View) {
		if u := v.Uploads(x.b.ID); len(u) != 1 || u[0].ID != "u2" {
			t.Errorf("uploads left: %v", u)
		}
		l, err := v.SnapshotsOf(x.b.ID), error(nil)
		if len(l) != 1 || err != nil {
			t.Errorf("%v", l)
		}
	})
	if i, _ := x.ino(".snapshots/s/logs/5/x"); i == nil {
		t.Error("what a snapshot has was deleted")
	}

	// Asked for what isn't due, or isn't there, nothing happens.
	var out Expired
	x.must("expire", &Expire{Bucket: "demo", Items: []LifeItem{{Path: "other"}, {Path: "logsfolder"}, {Path: "logsfolder/"}, {Path: "none"}, {Path: "a//b"}, {Path: "other", At: 7}, {Upload: "u2"}, {Upload: "u1"}, {Path: ".snapshots/s/other"}}}, &out)
	if out.Deleted != 0 {
		t.Errorf("%d deleted", out.Deleted)
	}

	// Rules that are changed meanwhile begin anew, and an old "done" isn't noted.
	x.noon(1)
	var w *LifeWalk
	x.view(func(v *View) { w = v.LifeToday(x.now())[0] })
	x.must("bucket-lifecycle", &SetLifecycle{Bucket: "demo", Rules: []LifeRule{{Days: 9}}}, nil)
	x.must("lifecycle-done", w.Done(), nil)
	x.view(func(v *View) {
		if _, _, err := v.LifeNext(w, x.now(), 0); CodeOf(err) != Changed || len(v.LifeToday(x.now())) != 1 {
			t.Errorf("went on with rules that aren't there any more: %v", err)
		}
	})
	x.must("bucket-lifecycle", &SetLifecycle{Bucket: "demo"}, nil)
	x.view(func(v *View) {
		if len(v.LifeToday(x.now())) != 0 {
			t.Error("something to do without rules")
		}
	})
	x.same()
}
