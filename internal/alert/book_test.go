package alert

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

func down(id string) Found {
	return Found{Key: meta.Named(Server, id), Kind: Server, Level: meta.AlertBad, Text: "Chunk server " + id + " is down."}
}

// play is a book with a clock, told every 10 seconds.
type play struct {
	t    *testing.T
	b    *Book
	now  int64
	sent []string
	fail bool
}

func newPlay(t *testing.T) *play {
	return &play{t: t, b: &Book{Epoch: 1}, now: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC).UnixNano()}
}

// pass lets time go by, with the same found all along.
func (p *play) pass(d time.Duration, l *Look) {
	for end := p.now + int64(d); p.now < end; {
		p.now += int64(10 * time.Second)
		p.b.Take(l, p.now, Times{})
		if m := p.b.For("email", p.now, Times{}); m != nil && !p.fail {
			names := func(l []Entry) string {
				var s []string
				for _, e := range l {
					s = append(s, e.Key)
				}
				return strings.Join(s, ",")
			}
			p.sent = append(p.sent, fmt.Sprintf("new:%s over:%s still:%s", names(m.New), names(m.Over), names(m.Still)))
			p.b.Sent("email", m, p.now)
		}
	}
}

func (p *play) want(l ...string) {
	p.t.Helper()
	if !slices.Equal(p.sent, l) {
		p.t.Errorf("sent:\n%s\nnot:\n%s", strings.Join(p.sent, "\n"), strings.Join(l, "\n"))
	}
	p.sent = nil
}

var well = &Look{}

func found(l ...Found) *Look { return &Look{Found: l} }

func TestOneWhenItBeginsOneWhenItIsOver(t *testing.T) {
	p := newPlay(t)
	p.pass(time.Minute, well)
	p.pass(time.Minute, found(down("a"))) // a restart
	p.pass(10*time.Minute, well)
	p.want()
	p.pass(time.Hour, found(down("a")))
	p.want("new:server/a over: still:")
	p.pass(4*time.Minute, well)
	p.want()
	p.pass(10*time.Minute, well)
	p.want("new: over:server/a still:")
	p.pass(48*time.Hour, well)
	p.want()
	if len(p.b.Entries) != 0 {
		t.Error("something is kept for ever:", p.b.Entries)
	}
}

func TestRemindedOnceADay(t *testing.T) {
	p := newPlay(t)
	p.pass(12*time.Hour, found(down("a")))
	p.pass(60*time.Hour+time.Minute*10, found(down("a"), down("b")))
	// The second one names the first too, so the next is a day after that.
	p.want("new:server/a over: still:", "new:server/b over: still:server/a", "new: over: still:server/a,server/b", "new: over: still:server/a,server/b")
}

func TestSeveralInOneMessage(t *testing.T) {
	p := newPlay(t)
	p.pass(20*time.Second, found(down("a")))
	p.pass(5*time.Minute, found(down("a"), down("b"), down("c")))
	p.want("new:server/a,server/b,server/c over: still:")
	p.pass(20*time.Second, found(down("c")))
	p.pass(20*time.Minute, well)
	p.want("new: over:server/a,server/b,server/c still:")
}

func TestNoFlapping(t *testing.T) {
	p := newPlay(t)
	// It comes and goes, and that is one alert, although it is never down for long.
	for range 60 {
		p.pass(50*time.Second, found(down("a")))
		p.pass(20*time.Second, well)
	}
	p.want("new:server/a over: still:")
	// Up for 6 minutes at a time is over at first, but not again and again.
	for range 60 {
		p.pass(6*time.Minute, well)
		p.pass(3*time.Minute, found(down("a")))
	}
	if n := len(p.sent); n > 3 {
		t.Errorf("%d messages in 9 hours: %q", n, p.sent)
	}
	p.sent = nil
	p.pass(2*time.Hour, well)
	p.want("new: over:server/a still:")
}

func TestWorse(t *testing.T) {
	p := newPlay(t)
	full := Found{Key: "diskfull/a /d", Kind: DiskFull, Level: meta.AlertWarn, Text: "91%"}
	p.pass(time.Hour, found(full))
	p.want("new:diskfull/a /d over: still:")
	full.Level = meta.AlertBad
	p.pass(time.Hour, found(full))
	p.want("new:diskfull/a /d over: still:")
	full.Level = meta.AlertWarn // no news
	p.pass(time.Hour, found(full))
	p.want()
}

// What can't be told is as it was.
func TestUnknownStays(t *testing.T) {
	p := newPlay(t)
	disk := Found{Key: "disk/a /d", Kind: Disk, Level: meta.AlertBad, Text: "broken"}
	p.pass(time.Hour, found(disk))
	p.pass(3*time.Hour, &Look{Found: []Found{down("a")}, Unknown: []string{"disk/a "}})
	p.want("new:disk/a /d over: still:", "new:server/a over: still:disk/a /d")
	p.pass(time.Hour, well)
	p.want("new: over:disk/a /d,server/a still:")
}

func TestHappenedOnce(t *testing.T) {
	p := newPlay(t)
	bad := Found{Key: "damaged/a", Kind: Damaged, Level: meta.AlertWarn, Text: "1", Until: p.now + int64(24*time.Hour)}
	p.pass(10*time.Second, found(bad))
	p.pass(23*time.Hour, well) // as a new master sees it, which doesn't know
	p.want("new:damaged/a over: still:")
	p.pass(2*time.Hour, well)
	p.want("new: over:damaged/a still:")
}

// Another master goes on with a copy of the book, and says nothing twice.
func TestAnotherMaster(t *testing.T) {
	p := newPlay(t)
	p.pass(time.Hour, found(down("a"), down("b")))
	p.want("new:server/a,server/b over: still:")
	var b Book
	if err := meta.Decode(meta.Encode(p.b), &b); err != nil {
		t.Fatal(err)
	}
	b.Epoch = 2
	if !b.Newer(p.b) || p.b.Newer(&b) || b.Newer(&b) {
		t.Error("which is newer")
	}
	p.b = &b
	p.pass(time.Hour, found(down("a")))
	p.want("new: over:server/b still:server/a")
}

// A message that can't be sent is made anew each time, and says what is so then.
func TestCannotSend(t *testing.T) {
	p := newPlay(t)
	p.fail = true
	p.pass(time.Hour, found(down("a"), down("b")))
	p.pass(time.Hour, found(down("b")))
	p.fail = false
	p.pass(time.Minute, found(down("b")))
	p.want("new:server/b over: still:")
	// Told that it began, and not yet that it is over, when it comes back.
	p.fail = true
	p.pass(10*time.Minute, well)
	p.fail = false
	p.pass(time.Minute, found(down("b")))
	p.want()
	p.pass(3*time.Hour, well)
	p.want("new: over:server/b still:")
	p.pass(3*time.Hour, well)
	if len(p.b.Entries) != 0 {
		t.Error("kept:", p.b.Entries)
	}
}

func TestNotToldOfItself(t *testing.T) {
	p := newPlay(t)
	p.pass(2*time.Hour, found(Found{Key: "sending/email", Kind: Sending, Level: meta.AlertWarn}, Found{Key: "sending/webhook", Kind: Sending, Level: meta.AlertWarn}))
	p.want("new:sending/webhook over: still:")
}

func TestList(t *testing.T) {
	p := newPlay(t)
	p.pass(5*time.Minute, found(Found{Key: "quota/x", Kind: Quota, Level: meta.AlertWarn}, down("a")))
	l := p.b.List()
	if len(l) != 2 || l[0].Key != "server/a" || l[0].Raised == 0 || l[1].Raised != 0 {
		t.Errorf("%+v", l)
	}
	p.pass(time.Minute, well)
	if l = p.b.List(); len(l) != 2 || !l[0].Ending {
		t.Errorf("%+v", l)
	}
	p.pass(10*time.Minute, well)
	if l = p.b.List(); len(l) != 0 {
		t.Errorf("%+v", l)
	}
}

func TestCheck(t *testing.T) {
	const now = int64(1_800_000_000) * 1e9
	disk := func(path string, free uint64) meta.DiskStatus {
		return meta.DiskStatus{ID: path, Path: path, Total: 1000e9, Free: free * 1e9, Up: true}
	}
	good := func() *meta.Status {
		s := &meta.Status{Repair: meta.RepairStatus{LastRound: 1, Scanned: 5}}
		for _, m := range []string{"m1", "m2", "m3"} {
			s.Masters = append(s.Masters, meta.MasterStatus{ID: m, Mode: "following", Reachable: true, Version: "1.0.0"})
		}
		for _, c := range []string{"c1", "c2"} {
			s.Servers = append(s.Servers, meta.ServerStatus{Server: meta.Server{ID: c}, Up: true, Version: "1.0.0", DiskStats: []meta.DiskStatus{disk("/a", 500), disk("/b", 500)}})
		}
		return s
	}
	rule := func(last int64) *meta.Snapshotting {
		return &meta.Snapshotting{Rules: []meta.SnapRule{{Every: int64(time.Hour), Keep: int64(time.Hour), Last: last}}}
	}
	for name, x := range map[string]struct {
		change  func(*meta.Status)
		buckets []*meta.Bucket
		want    string // keys and levels
		unknown string
	}{
		"well":          {func(*meta.Status) {}, []*meta.Bucket{{Name: "a", Bytes: 5}, {Name: "b", Bytes: 5, Quota: 100, Snaps: rule(now)}}, "", ""},
		"a master":      {func(s *meta.Status) { s.Masters[1].Reachable = false }, nil, "master/m2 bad", "clock/master m2,masterfull/m2"},
		"a stopped one": {func(s *meta.Status) { s.Masters[1].Mode = "stopped: no space" }, nil, "master/m2 bad", ""},
		"a server":      {func(s *meta.Status) { s.Servers[0].Up = false; s.Servers[0].DiskStats[0].Error = "x" }, nil, "server/c1 bad", "disk/c1 ,diskfull/c1 ,clock/chunk server c1"},
		"disks":         {func(s *meta.Status) { s.Servers[0].DiskStats[0].Error = "x"; s.Servers[1].DiskStats[1].Up = false }, nil, "disk/c1 /a bad,disk/c2 /b bad", ""},
		"a full disk":   {func(s *meta.Status) { s.Servers[0].DiskStats[0].Free = 100e9; s.Servers[0].DiskStats[1].Free = 0 }, nil, "diskfull/c1 /a warn,diskfull/c1 /b bad", ""},
		"nearly full":   {func(s *meta.Status) { s.Servers[0].DiskStats[0].Free = 101e9 }, nil, "", ""},
		"all full": {func(s *meta.Status) {
			for i := range s.Servers {
				s.Servers[i].DiskStats = []meta.DiskStatus{disk("/a", 140)}
			}
		}, nil, "space/ warn", ""},
		"but not the empty": {func(s *meta.Status) {
			s.Servers[0].Draining = true
			s.Servers[1].DiskStats = []meta.DiskStatus{disk("/a", 120)}
		}, nil, "space/ warn", ""},
		"copies":         {func(s *meta.Status) { s.Repair.Under, s.Repair.Lost = 3, 1 }, nil, "lost/ bad,copies/ bad", ""},
		"not looked yet": {func(s *meta.Status) { s.Repair = meta.RepairStatus{Under: 3} }, nil, "", "copies,lost"},
		"versions":       {func(s *meta.Status) { s.Servers[1].Version = "1.0.1" }, nil, "version/ warn", ""},
		"an old one":     {func(s *meta.Status) { s.Servers[1].Version = "" }, nil, "", ""},
		"clocks":         {func(s *meta.Status) { s.Masters[2].ClockBy = -6e9; s.Servers[0].ClockBy = 4e9 }, nil, "clock/master m3 warn", ""},
		"buckets": {func(*meta.Status) {}, []*meta.Bucket{{Name: "a", Bytes: 90, Quota: 100}, {Name: "b", Bytes: 100, Quota: 100}, {Name: "c", Snaps: rule(now - int64(2*time.Hour))}},
			"quota/a warn,quota/b bad,snapshot/c warn", ""},
		"stuck": {func(s *meta.Status) { s.Stuck = make([]meta.Stuck, 2) }, nil, "stuck/ bad", ""},
	} {
		s := good()
		x.change(s)
		l := Check(s, x.buckets, Limits{}, now, 0)
		var got []string
		for _, f := range l.Found {
			got = append(got, f.Key+" "+f.Level)
			if f.Text == "" || strings.Contains(f.Text, "%!") || f.Kind != strings.SplitN(f.Key, "/", 2)[0] {
				t.Errorf("%s: %+v", name, f)
			}
		}
		if g := strings.Join(got, ","); g != x.want {
			t.Errorf("%s: %q, not %q", name, g, x.want)
		}
		if g := strings.Join(l.Unknown, ","); g != x.unknown {
			t.Errorf("%s: unknown %q, not %q", name, g, x.unknown)
		}
	}
	var many []*meta.Bucket
	for i := range 1000 {
		many = append(many, &meta.Bucket{Name: fmt.Sprintf("b%04d", i), Bytes: 100, Quota: 100})
	}
	if l := Check(good(), many, Limits{}, now, 0); len(l.Found) != most+1 || !strings.Contains(l.Found[most].Text, "950 more") {
		t.Error("with very many buckets:", len(l.Found))
	}
}
