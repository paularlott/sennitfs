package master

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/wire"
)

// rig is an active master's term with the real state, without a log, and chunk
// servers that only keep which copies they have.
type rig struct {
	t      testing.TB
	state  *meta.State
	index  uint64
	term   *term
	bucket *meta.Bucket

	log     sync.Mutex // held while an entry is applied
	mu      sync.Mutex
	stored  map[diskKey]map[meta.Stamp]meta.Hash
	pulls   int
	join    func(id string, disks int)
	ago     time.Duration       // that much earlier entries say they are
	ahead   time.Duration       // that much later entries say they are
	noSync  bool                // the chunk servers don't know of it
	synced  map[meta.Stamp]bool // copies flushed since they were made
	key     wire.ClusterKey
	poses   string                                   // the chunk server that all say they are, "" for who they are
	fail    func(what, server string) error          // "pull", "condemn" (of the master, with no server)
	state4  func(server, disk string) wire.CopyState // what a verify finds, 0 for what is there
	ordered []string                                 // what was done, in order
}

// A disk, and a chunk that is a hundredth of it.
const (
	size  = 400_000_000
	piece = 4_000_000
)

// newRig has servers, each on its own machine and with as many disks of one size
// as given, and a bucket with copies.
func newRig(t testing.TB, copies int, disks ...int) *rig {
	r := &rig{t: t, stored: map[diskKey]map[meta.Stamp]meta.Hash{}, synced: map[meta.Stamp]bool{}}
	var err error
	if r.state, err = meta.Open(t.TempDir(), 0, nil); err != nil {
		t.Fatal(err)
	}
	r.key = wire.NewClusterKey()
	server, client, err := r.key.TLS()
	if err != nil {
		t.Fatal(err)
	}
	call := wire.NewCaller(client)
	m := &Master{state: r.state, cfg: Config{Caller: call, ToChunks: call, Keys: wire.Ring{r.key}}}
	m.cfg.Timing.defaults()
	ctx, cancel := context.WithCancel(context.Background())
	x := &term{m: m, log: slog.New(slog.DiscardHandler), epoch: 1, begun: time.Now(), ctx: ctx, cancel: cancel, live: map[string]*live{},
		jobs: map[meta.Hash]bool{}, late: newLate(1), toPlace: newToPlace(), repairs: make(chan struct{}, 8), scan: make(chan struct{}, 1), bad: make(chan wire.Bad, 100),
		pace: pace{rate: 1e15}, bal: balance{pace: pace{rate: 1e15}, refused: map[diskKey]time.Time{}}}
	x.own = r.own
	r.term = x
	t.Cleanup(func() {
		cancel()
		m.cfg.Caller.Close()
		r.state.Close()
	})
	r.must("init", &meta.Init{ChunkSize: 4 << 20, Timing: meta.Timing{Ticket: int64(time.Hour), Unused: int64(time.Hour), Session: int64(time.Minute),
		Removed: int64(time.Hour), Build: int64(time.Hour)}})
	r.must("bucket-create", &meta.CreateBucket{Name: "files", Copies: copies})
	if err := r.state.View(func(v *meta.View) error { r.bucket, err = v.Bucket("files"); return err }); err != nil {
		t.Fatal(err)
	}
	r.join = func(id string, count int) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		r.serve(mux, id)
		s := wire.Serve(l, mux, server, nil, slog.New(slog.DiscardHandler))
		t.Cleanup(func() { s.Close() })
		rec := meta.Server{ID: id, Machine: "machine-" + id, Addr: l.Addr().String(), Instance: "i"}
		var status []meta.DiskStatus
		for d := range count {
			disk := fmt.Sprintf("%s-d%d", id, d)
			rec.Disks = append(rec.Disks, meta.Disk{ID: disk, Path: "/" + disk})
			status = append(status, meta.DiskStatus{ID: disk, Total: size, Free: size, Up: true})
		}
		r.must("server-put", &meta.PutServer{Server: rec})
		x.live[id] = &live{hello: wire.Hello{Instance: "i", Server: rec, Disks: status}, seen: time.Now(), checked: true}
	}
	for n, count := range disks {
		r.join(fmt.Sprint("s", n+1), count)
	}
	return r
}

func (r *rig) serve(mux *http.ServeMux, id string) {
	wire.Handle(mux, "/chunks/pull", func(_ context.Context, p *wire.Pull) (any, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.pulls++
		r.ordered = append(r.ordered, "pull "+id)
		if r.fail != nil {
			if err := r.fail("pull", id); err != nil {
				return nil, err
			}
		}
		if len(p.From) == 0 {
			return nil, errors.New("from where?")
		}
		if p.Disk == "" { // as a chunk server chooses
			r.state.View(func(v *meta.View) error {
				for _, s := range v.Servers() {
					for _, d := range s.Disks {
						if s.ID == id && (p.Disk == "" || slices.Contains(s.DrainDisks, p.Disk)) {
							p.Disk = d.ID
						}
					}
				}
				return nil
			})
		}
		c := meta.Copy{Server: id, Disk: p.Disk}
		rand.Read(c.Stamp[:])
		r.put(c, p.Hash)
		return r.receipt(id, p.Hash, c), nil
	})
	wire.Handle(mux, "/chunks/list", func(_ context.Context, l *wire.ListChunks) (any, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		out := &wire.ChunkList{}
		for s, h := range r.stored[diskKey{id, l.Disk}] {
			if bytes.Compare(h[:], l.After[:]) > 0 {
				out.Items = append(out.Items, chunkstore.Info{Hash: h, Stamp: s, Size: piece, StoredAt: 1000})
			}
		}
		slices.SortFunc(out.Items, func(a, b chunkstore.Info) int { return bytes.Compare(a.Hash[:], b.Hash[:]) })
		return out, nil
	})
	wire.Handle(mux, "/chunks/verify", func(_ context.Context, v *wire.Verify) (any, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		out := wire.Verified{Synced: v.Sync && !r.noSync}
		for _, i := range v.Items {
			if v.Sync {
				r.synced[i.Copy.Stamp] = true
			}
		}
		for _, i := range v.Items {
			state := wire.Missing
			if r.stored[diskKey{id, i.Copy.Disk}][i.Copy.Stamp] == i.Hash {
				state = wire.Good
			}
			if r.state4 != nil {
				if s := r.state4(id, i.Copy.Disk); s != 0 {
					state = s
				}
			}
			r.ordered = append(r.ordered, "verify "+id)
			out.States = append(out.States, state)
			out.Receipts = append(out.Receipts, *r.receipt(id, i.Hash, i.Copy))
		}
		return &out, nil
	})
}

// receipt is what a chunk server gives for a copy.
func (r *rig) receipt(id string, h meta.Hash, c meta.Copy) *meta.Receipt {
	rc := &meta.Receipt{Hash: h, Copy: c}
	if r.poses != "" {
		rc.Copy.Server = r.poses
	}
	rc.Prove(r.key.Derive(meta.ReceiptPurpose(id)))
	return rc
}

func (r *rig) put(c meta.Copy, h meta.Hash) {
	k := diskKey{c.Server, c.Disk}
	if r.stored[k] == nil {
		r.stored[k] = map[meta.Stamp]meta.Hash{}
	}
	r.stored[k][c.Stamp] = h
}

func (r *rig) apply(op string, body any) *meta.Reply {
	cmd := meta.NewCommand(op, body)
	cmd.Now = time.Now().Add(r.ahead).UnixNano()
	r.log.Lock() // one after the other, as in the real one
	defer r.log.Unlock()
	res, err := r.state.Apply([]mlog.Entry{{Index: r.index + 1, Epoch: 1, Data: meta.Encode(cmd)}})
	if err != nil {
		r.t.Fatal(err)
	}
	r.index++
	return res[0].(*meta.Reply)
}

func (r *rig) must(op string, body any) {
	r.t.Helper()
	if x := r.apply(op, body); x.Err != nil {
		r.t.Fatal(op, x.Err)
	}
}

func (r *rig) own(_ context.Context, op string, body, out any) error {
	r.mu.Lock()
	fail := r.fail
	r.ordered = append(r.ordered, op)
	r.mu.Unlock()
	if fail != nil {
		if err := fail(op, ""); err != nil {
			return err
		}
	}
	had := map[meta.Hash][]meta.Copy{}
	if a, ok := body.(*meta.AddCopies); ok {
		for _, x := range a.Copies {
			if c := r.chunk(x.Hash); c != nil {
				had[x.Hash] = c.Copies
			}
		}
	}
	x := r.apply(op, body)
	if x.Err != nil {
		return x.Err
	}
	// No copy goes for one that may only be in memory.
	if a, ok := body.(*meta.AddCopies); ok {
		for _, n := range a.Copies {
			now := r.chunk(n.Hash)
			for _, c := range had[n.Hash] {
				r.mu.Lock()
				flushed := r.synced[n.Copy.Stamp]
				r.mu.Unlock()
				if !flushed && now != nil && !slices.Contains(now.Copies, c) {
					r.t.Error("a copy went for one that isn't on the disk", c, n.Copy)
				}
			}
		}
	}
	if out != nil {
		return meta.Decode(x.Body, out)
	}
	return nil
}

// write makes n chunks of a hundredth of a disk, each with a copy on every disk in on, and
// counts them in what the disks say they have.
func (r *rig) write(n int, on ...diskKey) (hashes []meta.Hash) {
	for range n {
		var h meta.Hash
		rand.Read(h[:])
		var receipts []meta.Receipt
		for _, k := range on {
			c := meta.Copy{Server: k.server, Disk: k.disk}
			rand.Read(c.Stamp[:])
			r.put(c, h)
			receipts = append(receipts, meta.Receipt{Hash: h, Copy: c})
			d := r.disk(k)
			d.Free -= piece
			d.Used += piece
		}
		r.must("put-object", &meta.PutObject{Bucket: "files", Path: h.String(), Pieces: []meta.Piece{{Hash: h, Size: piece}}, Size: piece,
			Receipts: receipts, Ticket: time.Now().Add(r.ahead).UnixNano()})
		hashes = append(hashes, h)
	}
	return hashes
}

func (r *rig) disk(k diskKey) *meta.DiskStatus {
	l := r.term.live[k.server].hello.Disks
	return &l[slices.IndexFunc(l, func(d meta.DiskStatus) bool { return d.ID == k.disk })]
}

func (r *rig) chunk(h meta.Hash) (c *meta.Chunk) {
	r.state.View(func(v *meta.View) error { c, _ = v.Chunk(h); return nil })
	return c
}

// count returns how many copies the records have on each disk, and fails on two
// on one machine or a copy that the disk doesn't have.
func (r *rig) count(hashes []meta.Hash) map[diskKey]int {
	r.t.Helper()
	n := map[diskKey]int{}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range hashes {
		machines := map[string]bool{}
		for _, c := range r.chunk(h).Copies {
			if machines[c.Server] {
				r.t.Fatal("two copies on one machine", r.chunk(h).Copies)
			}
			machines[c.Server] = true
			if r.stored[diskKey{c.Server, c.Disk}][c.Stamp] != h {
				r.t.Fatal("a record of a copy that isn't there")
			}
			n[diskKey{c.Server, c.Disk}]++
		}
	}
	return n
}

func (r *rig) condemned() (n int) {
	r.state.View(func(v *meta.View) error {
		for _, s := range v.Servers() {
			n += len(v.CondemnedOn(s.ID, nil, 10000))
		}
		return nil
	})
	return n
}

var (
	d1 = diskKey{"s1", "s1-d0"}
	d2 = diskKey{"s2", "s2-d0"}
	d3 = diskKey{"s3", "s3-d0"}
)

func TestBalanceMoves(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	h := r.write(60, d1, d2) // 60% on two, nothing on the third
	evening := false
	moved, _, _ := r.term.even(&evening)
	n := r.count(h)
	// 120 copies, so 40 each, give or take the hysteresis of 2 points.
	if moved < 30 || n[d3] != moved || n[d3] < 34 || n[d1]+n[d2]+n[d3] != 120 || n[d1] > 44 || n[d2] > 44 {
		t.Fatal("moved", moved, n)
	}
	if got := r.condemned(); got != moved {
		t.Error("condemned", got, "of", moved)
	}
	if len(r.synced) != moved || r.pulls != moved {
		t.Error("not all copies were on the disk before the old ones went:", len(r.synced), r.pulls, moved)
	}
	// Copy, read back, record, read the one that stays, condemn.
	var order []string
	for _, x := range r.ordered {
		word := x
		if len(word) > 3 && (word[:4] == "pull" || word[:4] == "veri") {
			word = word[:4]
		}
		if len(order) == 0 || order[len(order)-1] != word {
			order = append(order, word)
		}
	}
	if i := slices.Index(order, "copies-add"); i < 2 || order[i-1] != "veri" || order[i+1] != "veri" || order[i+2] != "condemn" {
		t.Error("done in the order", order)
	}

	// The disks still say they are as full as before, as they do until what is
	// condemned is deleted. Nothing is to move again.
	if moved, _, _ := r.term.even(&evening); moved != 0 {
		t.Error("moved again while the old copies wait to be deleted:", moved)
	}
}

// What is asked for is done where it wouldn't begin by itself, more exactly, and
// then it is over.
func TestBalanceAsked(t *testing.T) {
	r := newRig(t, 1, 1, 1, 1)
	h := append(r.write(4, d1), r.write(1, d2)...)
	r.write(1, d3)
	r.term.m.cfg.Timing.NoBalance = true
	evening := false
	if moved, _, walked := r.term.even(&evening); moved != 0 || walked {
		t.Fatal("moved by itself", moved)
	}
	status := func() meta.BalanceStatus {
		var s meta.Status
		r.term.balanced(&s)
		return s.Balance
	}
	r.term.evenNow(true)
	if b := status(); !b.Asked || !b.Moving {
		t.Fatalf("%+v", b)
	}
	// A server that restarts is waited for, and the request isn't forgotten.
	r.term.live["s2"].checked = false
	if moved, _, _ := r.term.even(&evening); moved != 0 || !status().Asked {
		t.Fatal("moved", moved, status())
	}
	r.term.live["s2"].checked = true
	moved, _, _ := r.term.even(&evening)
	if n := r.count(h); moved != 2 || n[d1] != 2 {
		t.Fatal("moved", moved, n)
	}
	if again, _, _ := r.term.even(&evening); again != 0 || evening || status().Asked || status().Moving {
		t.Fatalf("again %d, %+v", again, status())
	}
	if b := status(); b.Ended == 0 || b.Stuck || b.Ends != 2 {
		t.Errorf("%+v", b)
	}
	r.write(3, d1)
	r.term.evenNow(true)
	r.term.evenNow(false)
	if moved, _, _ := r.term.even(&evening); moved != 0 || status().Asked || status().Moving {
		t.Fatalf("stopped, but moved %d, %+v", moved, status())
	}
}

// A server that has a copy of every chunk can look empty, as the others have other
// files. Then it ends, says so, and never promises bytes that can't move.
func TestBalanceStuck(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	h := append(r.write(3, d1, d3), r.write(3, d2, d3)...)
	for _, k := range []diskKey{d1, d2} {
		d := r.disk(k)
		d.Free -= d.Total / 4
	}
	status := func() meta.BalanceStatus {
		var s meta.Status
		r.term.balanced(&s)
		return s.Balance
	}
	if b := status(); b.Ended != 0 {
		t.Fatalf("%+v", b)
	}
	r.term.evenNow(true)
	evening := false
	if moved, _, walked := r.term.even(&evening); moved != 0 || !walked {
		t.Fatal("moved", moved, walked)
	}
	if b := status(); b.Asked || b.Ended == 0 || !b.Stuck || b.Ends != 0 || b.Left != 0 {
		t.Errorf("%+v", b)
	}
	if n := r.count(h); n[d3] != 6 {
		t.Error(n)
	}
	// Asked for again, the last result is no longer told of.
	r.term.evenNow(true)
	if b := status(); !b.Asked || b.Ended != 0 || b.Left != 0 {
		t.Errorf("%+v", b)
	}
}

func TestBalanceLeavesAlone(t *testing.T) {
	for name, do := range map[string]func(r *rig){
		"the new copy can't be read": func(r *rig) {
			r.state4 = func(server, _ string) wire.CopyState {
				if server == "s3" {
					return wire.Corrupt
				}
				return 0
			}
		},
		"a chunk server doesn't flush first": func(r *rig) { r.noSync = true },
		"switched off":                       func(r *rig) { r.term.m.cfg.Timing.NoBalance = true },
		"a server is restarting": func(r *rig) {
			r.term.live["s2"].seen = time.Now().Add(-time.Minute)
		},
		"maintenance":                 func(r *rig) { r.must("maintenance", &meta.SetMaintenance{On: true}) },
		"a server isn't compared yet": func(r *rig) { r.term.live["s2"].checked = false },
		"not uneven enough":           func(r *rig) { r.term.m.cfg.Timing.BalancePercent = 70 },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, 2, 1, 1, 1)
			h := r.write(60, d1, d2)
			do(r)
			evening := false
			r.term.even(&evening)
			if n := r.count(h); n[d1] != 60 || n[d2] != 60 || n[d3] != 0 {
				t.Error(n)
			}
			if got := r.condemned(); got != 0 {
				t.Error("condemned", got)
			}
		})
	}
}

func TestBalanceKeepsWhenTheOtherIsBad(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	h := r.write(60, d1, d2)
	// The copies that would stay can't be read, on either server.
	r.state4 = func(server, _ string) wire.CopyState {
		if server != "s3" {
			return wire.Corrupt
		}
		return 0
	}
	evening := false
	r.term.even(&evening)
	if got := r.condemned(); got != 0 {
		t.Error("condemned", got, "copies though the ones to keep are damaged")
	}
	for _, x := range h {
		if len(r.chunk(x).Copies) < 2 {
			t.Fatal(r.chunk(x).Copies)
		}
	}
}

func TestBalanceNewMaster(t *testing.T) {
	r := newRig(t, 1, 1, 1)
	h := r.write(60, d1)
	// The master fails once the new copies are noted.
	r.fail = func(what, _ string) error {
		if what == "condemn" {
			return errors.New("not active")
		}
		return nil
	}
	evening := false
	r.term.even(&evening)
	two := 0
	for _, x := range h {
		if len(r.chunk(x).Copies) == 2 {
			two++
		}
	}
	if two < 25 || r.condemned() != 0 {
		t.Fatal(two, r.condemned())
	}
	// The next one removes the copies too many, from the fuller disk.
	r.fail = nil
	r.disk(d2).Free -= uint64(two) * piece
	for _, x := range h {
		r.term.cut(x)
	}
	if n := r.count(h); n[d1] != 60-two || n[d2] != two {
		t.Error(n, two)
	}
}

func TestBalanceTargetFails(t *testing.T) {
	r := newRig(t, 1, 1, 1, 1)
	h := r.write(60, d1)
	r.fail = func(what, server string) error {
		if what == "pull" && server == "s2" {
			return errors.New("no space")
		}
		return nil
	}
	evening := false
	_, again, _ := r.term.even(&evening)
	n := r.count(h)
	if !again || n[d2] != 0 || n[d1]+n[d3] != 60 {
		t.Error(again, n)
	}
	// What is on it still counts, so that the others aren't evened out as if it
	// weren't there, only to be evened out again.
	p, _ := r.term.places()
	if k := r.term.planFrom(p).by[d2]; !k.takes || !k.shut {
		t.Error("left out altogether", k.takes, k.shut)
	}
	// It is left alone for a while.
	pulls := r.pulls
	r.term.even(&evening)
	for _, x := range r.ordered[len(r.ordered)-(r.pulls-pulls):] {
		if x == "pull s2" {
			t.Error("tried again at once")
		}
	}
}

func TestDrainDisk(t *testing.T) {
	// Three machines and three copies: only another disk of the same will do.
	r := newRig(t, 3, 2, 1, 1)
	other := diskKey{"s1", "s1-d1"}
	h := r.write(20, d1, d2, d3)
	r.must("maintenance", &meta.SetMaintenance{On: true}) // draining goes on
	evening := false
	drains := func() meta.Drain {
		var s meta.Status
		r.state.View(func(v *meta.View) error {
			for _, x := range v.Servers() {
				s.Servers = append(s.Servers, meta.ServerStatus{Server: *x})
			}
			return nil
		})
		r.term.balanced(&s)
		if len(s.Balance.Drains) != 1 {
			t.Fatal(s.Balance.Drains)
		}
		return s.Balance.Drains[0]
	}
	r.must("server-drain", &meta.DrainServer{ID: "s1", Disk: "/s1-d0", Drain: true})
	// What the new copy is read as decides whether the record changes at all.
	r.state4 = func(_, disk string) wire.CopyState {
		if disk == other.disk {
			return wire.Corrupt
		}
		return 0
	}
	r.term.even(&evening)
	if n := r.count(h); n[d1] != 20 || r.condemned() != 0 {
		t.Fatal("replaced by a copy that can't be read", n)
	}
	if d := drains(); !d.Known || d.Left != 20 {
		t.Error("not counted:", d)
	}
	r.state4 = nil
	clear(r.term.bal.refused)
	if moved, _, _ := r.term.even(&evening); moved != 20 {
		t.Fatal("moved", moved)
	}
	if n := r.count(h); n[d1] != 0 || n[other] != 20 || r.condemned() != 20 {
		t.Fatal(n, r.condemned())
	}
	// Counted before the moves and down with each, so shown while they go on.
	if d := drains(); d.Disk != "/s1-d0" || !d.Known || d.Left != 0 {
		t.Error("not empty:", d)
	}
	// It stays drained when its server says hello again, and is given nothing.
	r.must("server-put", &meta.PutServer{Server: meta.Server{ID: "s1", Machine: "machine-s1", Addr: "x",
		Disks: []meta.Disk{{ID: d1.disk, Path: "/s1-d0"}, {ID: other.disk, Path: "/s1-d1"}}}})
	p, _ := r.term.places()
	if s := p.servers["s1"]; s.mayTake(d1.disk) || !s.mayTake(other.disk) {
		t.Error("may take", s.DrainDisks)
	}
	if x := r.apply("server-drain", &meta.DrainServer{ID: "s1", Disk: "/nowhere", Drain: true}); x.Err == nil {
		t.Error("drained a disk that there isn't")
	}
	r.must("server-drain", &meta.DrainServer{ID: "s1", Disk: d1.disk})
	p, _ = r.term.places()
	if !p.servers["s1"].mayTake(d1.disk) {
		t.Error("still draining")
	}
}
