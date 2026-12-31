package master

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

func groups(t *testing.T, s string) []meta.Group {
	l, err := meta.ParseGroups(s)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// work does what the master does by itself, until nothing changes any more.
func (r *rig) work() {
	r.t.Helper()
	x := r.term
	for range 40 {
		before := len(r.ordered)
		if err := x.round(); err != nil {
			r.t.Fatal(err)
		}
		x.wg.Wait()
		for more := true; more; {
			var batch []*move
			p, _ := x.places()
			l := x.toPlace.todo
			x.toPlace.todo = nil
			clear(x.toPlace.in)
			for _, h := range l {
				if m := x.rightful(p, h); m != nil && x.claim(h) {
					batch = append(batch, m)
				}
			}
			x.moveAll(batch)
			for _, m := range batch {
				if m.ok && m.more {
					x.place(m.h)
				}
			}
			more = len(x.toPlace.todo) > 0
		}
		evening := false
		x.even(&evening)
		if !slices.ContainsFunc(r.ordered[before:], func(s string) bool { return !strings.HasPrefix(s, "verify") }) {
			return
		}
	}
	r.t.Fatal("copies go on moving", x.stat)
}

// placed says on how many disks with each tag the copies of a chunk are, and
// fails if one isn't there.
func (r *rig) spots(h meta.Hash) (l []meta.Spot) {
	r.t.Helper()
	p, err := r.term.places()
	if err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.chunk(h).Copies {
		if r.stored[diskKey{c.Server, c.Disk}][c.Stamp] != h {
			r.t.Fatal("a copy on record that isn't there", c)
		}
		l = append(l, p.servers[c.Server].spot(c.Disk))
	}
	return l
}

func (r *rig) tag(server, disk string, tags ...string) {
	r.t.Helper()
	r.must("server-tag", &meta.TagServer{ID: server, Disk: disk, Add: tags})
}

func (r *rig) have(what string, hashes []meta.Hash, want map[string]int) {
	r.t.Helper()
	for _, h := range hashes {
		n := map[string]int{}
		for _, s := range r.spots(h) {
			for _, x := range s.Tags {
				n[x]++
			}
		}
		for x, k := range want {
			if n[x] != k {
				r.t.Fatal(what, "want", want, "got", r.spots(h))
			}
		}
	}
}

func TestPlaceByTags(t *testing.T) {
	r := newRig(t, 2, 2, 2, 2)
	r.term.m.cfg.Timing.NoBalance = true
	for _, s := range []string{"s1", "s2", "s3"} {
		r.tag(s, s+"-d0", "ssd")
		r.tag(s, s+"-d1", "hdd")
	}
	l := r.write(10, diskKey{"s1", "s1-d1"}, diskKey{"s2", "s2-d1"})
	r.work()
	r.have("no rule", l, map[string]int{"hdd": 2})

	r.must("bucket-update", &meta.UpdateBucket{Name: "files", Groups: groups(t, "3 ssd")})
	r.work()
	r.have("to ssd", l, map[string]int{"ssd": 3, "hdd": 0})
	r.must("bucket-update", &meta.UpdateBucket{Name: "files", Groups: groups(t, "1 ssd, 2 hdd")})
	r.work()
	r.have("some to hdd", l, map[string]int{"ssd": 1, "hdd": 2})
	r.must("bucket-update", &meta.UpdateBucket{Name: "files", Copies: 2})
	r.work()
	for _, h := range l {
		if len(r.spots(h)) != 2 {
			t.Fatal("not 2 copies any more", r.spots(h))
		}
	}
	if x := r.apply("bucket-update", &meta.UpdateBucket{Name: "files", Groups: groups(t, "2 sdd")}); x.Err == nil {
		t.Error("a tag that no disk has was taken")
	} else if want := "no disk has the tag sdd. There are: hdd, ssd"; x.Err.Text != want {
		t.Error(x.Err.Text)
	}
}

// With too few machines copies go to more disks of one, and apart once there
// are more machines.
func TestPlaceSharing(t *testing.T) {
	r := newRig(t, 1, 3, 2)
	l := r.write(5, diskKey{"s1", "s1-d0"})
	r.must("bucket-update", &meta.UpdateBucket{Name: "files", Copies: 3})
	r.work()
	machines := func(want int) {
		t.Helper()
		for _, h := range l {
			on, disks := map[string]bool{}, map[string]bool{}
			for _, s := range r.spots(h) {
				on[s.Machine], disks[s.Disk] = true, true
			}
			if len(disks) != 3 || len(on) != want {
				t.Fatal("copies on", r.spots(h))
			}
		}
	}
	machines(2)
	if r.term.stat.Sharing != 5 {
		t.Error("status says", r.term.stat)
	}
	third := newServer(t, r, "s3", 1)
	r.work()
	machines(3)
	if r.term.stat.Sharing != 0 || r.term.stat.Under != 0 {
		t.Error("status says", r.term.stat)
	}
	// One that is down for a moment is no reason to put copies together.
	r.term.live["s3"].seen = time.Now().Add(-10 * time.Second)
	r.work()
	r.term.live["s3"].seen = third
	r.work()
	machines(3)
}

func newServer(t *testing.T, r *rig, id string, disks int) time.Time {
	r.join(id, disks)
	r.term.live[id].seen = time.Now().Add(time.Hour)
	return r.term.live[id].seen
}

func TestArchive(t *testing.T) {
	r := newRig(t, 2, 2, 2, 2)
	r.term.m.cfg.Timing.NoBalance = true
	for _, s := range []string{"s1", "s2", "s3"} {
		r.tag(s, s+"-d0", "ssd")
		r.tag(s, s+"-d1", "hdd")
	}
	rule := &meta.Archiving{Groups: groups(t, "3 hdd"), After: int64(time.Hour)}
	on := []diskKey{{"s1", "s1-d0"}, {"s2", "s2-d0"}}
	fast, slow := map[string]int{"ssd": 2, "hdd": 0}, map[string]int{"ssd": 0, "hdd": 3}
	r.must("bucket-update", &meta.UpdateBucket{Name: "files", Groups: groups(t, "2 ssd"), Archive: rule})
	r.must("bucket-create", &meta.CreateBucket{Name: "other", Copies: 2, Groups: groups(t, "2 ssd")})
	old := r.write(6, on...)
	put := func(bucket string, h meta.Hash) {
		t.Helper()
		r.must("put-object", &meta.PutObject{Bucket: bucket, Path: "again/" + h.String(), Pieces: []meta.Piece{{Hash: h, Size: piece}}, Size: piece, Ticket: time.Now().Add(r.ahead).UnixNano()})
	}
	put("other", old[0])
	r.ahead = 150 * time.Minute
	young := r.write(4, on...)
	put("files", old[1])
	r.ahead = 3 * time.Hour
	r.work()
	r.have("written long ago", old[2:], slow)
	r.have("written lately", young, fast)
	r.have("written again before it was due", old[1:2], fast)
	// Each bucket gets what it asks for as far as there are machines, of which
	// three have these disks.
	r.have("not archived in another bucket", old[:1], map[string]int{"ssd": 1, "hdd": 2})
	if n := r.term.stat.Archived; n != 5 {
		t.Error("status says", n)
	}

	put("files", old[2])
	r.work()
	r.have("written again", old[2:3], fast)
	r.have("still archived", old[3:], slow)

	ino := func(h meta.Hash) (n uint64) {
		r.state.View(func(v *meta.View) error {
			b, _ := v.Bucket("files")
			i, err := v.Lookup(b.Root, h.String())
			if err != nil {
				t.Fatal(err)
			}
			n = i.Ino
			return nil
		})
		return n
	}
	x := r.apply("promote", &meta.Promote{Inos: []uint64{ino(old[3]), ino(young[0])}})
	var did meta.Promoted
	if x.Err != nil || meta.Decode(x.Body, &did) != nil || did.Files != 2 || !slices.Equal(did.Hashes, old[3:4]) {
		t.Fatal("promoted", did, x.Err)
	}
	r.work()
	r.have("promoted", old[3:4], fast)
	r.have("not promoted", old[4:], slow)

	r.must("bucket-update", &meta.UpdateBucket{Name: "files", Archive: &meta.Archiving{}})
	r.work()
	r.have("no rule any more", append(old, young...), fast)
	if x := r.apply("promote", &meta.Promote{Inos: []uint64{ino(old[3])}}); meta.CodeOf(x.Err) != meta.Invalid {
		t.Error("promoted without a rule:", x.Err)
	}
}

// Whatever is asked for in whatever order, all ends up where it belongs as far
// as that can be, no chunk is short of copies on the way there, and it ends.
func TestPlaceRandom(t *testing.T) {
	seeds := 100
	if testing.Short() {
		seeds = 5
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rnd := rand.New(rand.NewPCG(uint64(seed), 8))
			var disks []int
			for range 2 + rnd.IntN(3) {
				disks = append(disks, 1+rnd.IntN(3))
			}
			r := newRig(t, 1, disks...)
			r.term.m.cfg.Timing.NoBalance = rnd.IntN(2) == 0
			var all []diskKey
			for n, count := range disks {
				id := fmt.Sprint("s", n+1)
				r.tag(id, "", []string{"r1", "r2"}[rnd.IntN(2)])
				for d := range count {
					all = append(all, diskKey{id, fmt.Sprintf("%s-d%d", id, d)})
					r.tag(id, all[len(all)-1].disk, []string{"ssd", "hdd"}[rnd.IntN(2)])
				}
			}
			for _, x := range []string{"r1", "r2", "ssd", "hdd"} { // each exists
				r.tag(all[rnd.IntN(len(all))].server, "", x)
			}
			var hashes []meta.Hash
			rules := []string{"1", "2", "3", "2 ssd", "3 hdd", "1 r1, 1 r2", "2 r1+ssd/r2+hdd", "1 ssd, 2 hdd", "1 r1+ssd, 1", "2 r2, 1 r1"}
			for step := range 8 {
				rule := rules[rnd.IntN(len(rules))]
				did := ""
				switch k := all[rnd.IntN(len(all))]; rnd.IntN(4) {
				case 0:
					did = fmt.Sprint("another tag on ", k)
					r.must("server-tag", &meta.TagServer{ID: k.server, Disk: k.disk, Add: []string{"ssd"}, Remove: []string{"hdd"}})
					r.tag(all[0].server, "", "hdd")
				case 1:
					did = fmt.Sprint("another purpose of ", k)
					r.must("server-drain", &meta.DrainServer{ID: k.server, Disk: k.disk, Drain: rnd.IntN(3) == 0})
				default:
					did = rule
					r.must("bucket-update", &meta.UpdateBucket{Name: "files", Groups: groups(t, rule)})
				}
				for range 3 {
					hashes = append(hashes, r.allot()...)
				}
				r.work()
				var bad string
				p, _ := r.term.places()
				r.state.View(func(v *meta.View) error {
					for _, h := range hashes {
						c, _ := v.Chunk(h)
						need := needsOf(v, c)
						if need.wants == nil {
							need.wants = v.Wants(c)
						}
						var have []meta.Spot
						leaving := false
						for _, x := range p.good(c) {
							have = append(have, x.s.spot(x.c.Disk))
							leaving = leaving || x.s.leaving(x.c.Disk)
						}
						now, best := need.fit(have), need.fit(append(have[:len(have):len(have)], p.spotsFor(h)...))
						if best.worse(now) || now.worse(best) || now.missing == 0 && len(have) != len(now.used) {
							bad = fmt.Sprint(meta.ShowGroups(need.wants[0].Groups), " spread ", need.wants[0].Spread, " ", have, " ", now, " but could be ", best)
						}
						if leaving && now.missing == 0 && len(p.spotsFor(h)) > len(have)+2 && need.wants[0].Plain() {
							bad = fmt.Sprint("still on a disk that is emptied: ", have)
						}
					}
					return nil
				})
				if bad != "" {
					t.Fatal("step ", step, " ", did, ": ", bad)
				}
				for _, h := range hashes {
					r.spots(h)
				}
			}
		})
	}
}

// allot writes a chunk to where the master says, and the state takes it.
func (r *rig) allot() []meta.Hash {
	r.t.Helper()
	var h meta.Hash
	for i := range h {
		h[i] = byte(rand.IntN(256))
	}
	a, err := r.term.allocate(&meta.QAllocate{Bucket: r.bucket.ID, Chunks: []meta.Want{{Hash: h, Size: piece}}})
	if err != nil {
		if c := meta.CodeOf(err); c == meta.Unavailable || c == meta.Full {
			return nil // too many disks are being emptied, and the others may be full
		}
		r.t.Fatal(err)
	}
	var receipts []meta.Receipt
	for _, to := range a.Items[0].Servers {
		c := meta.Copy{Server: to.ID, Disk: to.Disk}
		if c.Disk == "" {
			c.Disk = r.term.live[to.ID].hello.Disks[0].ID
		}
		for i := range c.Stamp {
			c.Stamp[i] = byte(rand.IntN(256))
		}
		r.put(c, h)
		receipts = append(receipts, meta.Receipt{Hash: h, Copy: c})
	}
	r.must("put-object", &meta.PutObject{Bucket: "files", Path: h.String(), Pieces: []meta.Piece{{Hash: h, Size: piece}}, Size: piece,
		Receipts: receipts, Ticket: time.Now().UnixNano()})
	return []meta.Hash{h}
}
