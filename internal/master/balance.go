package master

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// Chunks are moved until the disks are about equally full for their size, and
// off disks that are being drained. A move is a copy to the new place, read
// back and on that disk, then recorded, and only then is the old copy
// condemned: after the others that stay were read, as for any copy too many.
// Between disks of one machine the record has one copy for both, so recording
// the new one condemns the old in the same entry. Whatever a master that fails
// leaves half done is a chunk with a copy too many, which the next one removes
// from the fullest disk.

const (
	balanceTick = 3 * time.Second
	moveBatch   = 256                     // chunks that are flushed, checked and noted together
	moveBytes   = 64 << 20                // and how much they are at most
	planAge     = 5 * time.Second         // then the numbers are read again
	heard       = 1500 * time.Millisecond // for a server's numbers to include a change
	refuseFor   = 30 * time.Second        // a disk that a copy couldn't be made on
)

// change is bytes that a disk got or lost that its server may not have told of.
type change struct {
	disk  diskKey
	bytes float64
	at    time.Time
}

type balance struct {
	pace pace

	mu         sync.Mutex
	came, went []change
	refused    map[diskKey]time.Time
	asked      bool // to even out now, however little there is to gain
	moving     bool
	found      bool   // a chunk could be moved since evening out began
	left       uint64 // bytes, about, once found
	moved      uint64 // chunks, since this master became active
	// Of the last one that was asked for: what moved was when it began, and how it
	// ended.
	asking uint64
	ended  time.Time
	ends   uint64
	stuck  bool
	// drains has how many copies are on each disk and server being drained:
	// counted before moving, and counted down. "" as disk is the whole server.
	drains map[diskKey]uint64
}

func (t *term) balancing() {
	evening := false
	var idle string // the signature at which there was nothing to do
	var until time.Time
	for sleep(t.ctx, balanceTick) {
		sig := fmt.Sprint(t.signature(), t.still())
		if sig == idle && time.Now().Before(until) && !t.askedFor() {
			continue
		}
		began := time.Now()
		moved, again, walked := t.even(&evening)
		if !walked && moved == 0 {
			// To find that takes a while when much waits to be deleted.
			idle, until = sig, time.Now().Add(min(50*time.Since(began), t.m.cfg.Timing.ScanEvery))
			continue
		}
		if !walked || moved > 0 {
			idle = ""
			continue
		}
		// All chunks were looked at and none could be moved.
		evening = false
		t.bal.mu.Lock()
		t.bal.moving, t.bal.found, t.bal.left = false, false, 0
		t.bal.mu.Unlock()
		wait := t.m.cfg.Timing.ScanEvery
		if again {
			// Something is still being drained, or a move couldn't be made.
			wait = min(wait, refuseFor)
		}
		idle, until = sig, time.Now().Add(wait)
	}
}

// evenNow starts evening out because a person asked for it, or stops that. It isn't in the log: a new master
// doesn't go on with it.
func (t *term) evenNow(on bool) {
	t.log.Info("asked to even out the disks", "on", on)
	t.bal.mu.Lock()
	defer t.bal.mu.Unlock()
	if on && !t.bal.asked {
		t.bal.asking, t.bal.ended = t.bal.moved, time.Time{}
	}
	t.bal.asked = on
}

// still says whether disks are left as uneven as they get: always, or for
// maintenance.
func (t *term) still() bool {
	off := t.m.cfg.Timing.NoBalance
	t.view(func(v *meta.View) error { off = off || v.Info().Maintenance; return nil })
	return off
}

func (t *term) askedFor() bool {
	t.bal.mu.Lock()
	defer t.bal.mu.Unlock()
	return t.bal.asked
}

// settled returns the chunk servers, if this is a time to move chunks: one that
// is restarting or not compared yet would be taken for gone.
func (t *term) settled() (*place, bool) {
	p, err := t.places()
	if err != nil {
		return nil, false
	}
	for _, s := range p.servers {
		if !s.Draining && (s.where == away && !t.missed(s) || s.where == up && !s.checked) {
			return nil, false
		}
	}
	return p, true
}

// planFrom makes a plan of the disks as they will be.
func (t *term) planFrom(p *place) *plan {
	// What is condemned is as good as gone, though it takes its room until the
	// delete wait is over.
	going := map[diskKey]float64{}
	t.view(func(v *meta.View) error {
		for _, s := range p.servers {
			for d, n := range v.Leaving(s.ID) {
				going[diskKey{s.ID, d}] = float64(n)
			}
		}
		return nil
	})
	now := time.Now()
	t.bal.mu.Lock()
	defer t.bal.mu.Unlock()
	// A server heard from since has these in its numbers.
	old := func(c change) bool {
		s := p.servers[c.disk.server]
		return s == nil || s.since.After(c.at.Add(heard))
	}
	t.bal.came, t.bal.went = slices.DeleteFunc(t.bal.came, old), slices.DeleteFunc(t.bal.went, old)
	for _, c := range t.bal.came {
		going[c.disk] -= c.bytes
	}
	for _, c := range t.bal.went {
		going[c.disk] += c.bytes
	}
	var l []tank
	for _, s := range p.servers {
		if s.where != up {
			continue
		}
		for id, d := range s.disks {
			k := diskKey{s.ID, id}
			if d.Total == 0 {
				continue
			}
			used := float64(d.Total) - float64(min(d.Free, d.Total)) - going[k]
			l = append(l, tank{key: k, machine: s.Machine, total: float64(d.Total), used: used, other: max(used-max(float64(d.Used)-going[k], 0), 0),
				takes: s.mayTake(id), shut: now.Before(t.bal.refused[k])})
		}
	}
	start := float64(t.m.cfg.Timing.BalancePercent) / 100
	if t.bal.asked {
		start /= 10
	}
	pl := newPlan(l, start)
	pl.pooled(t.pools(p))
	return pl
}

// pools are the disks that each bucket spreads copies over. There are none if
// every bucket does over all.
func (t *term) pools(p *place) (l [][]diskKey) {
	seen := map[string]bool{}
	tagged := false
	t.view(func(v *meta.View) error {
		for _, b := range v.Buckets() {
			groups := b.Rule(false)
			if b.Archive != nil {
				groups = append(slices.Clone(groups), b.Archive.Groups...)
			}
			for _, g := range groups {
				g.N = 1
				if seen[g.String()] {
					continue
				}
				seen[g.String()] = true
				tagged = tagged || len(g.Any) > 0
				var on []diskKey
				for _, s := range p.servers {
					for d := range s.disks {
						if g.Takes(s.TagsOf(d)) {
							on = append(on, diskKey{s.ID, d})
						}
					}
				}
				l = append(l, on)
			}
		}
		return nil
	})
	if !tagged {
		return nil
	}
	return l
}

type move struct {
	h        meta.Hash
	size     uint32
	from, to diskKey
	within   bool // between disks of one machine
	more     bool // it isn't the last one the chunk needs
	drain    bool
	cp       meta.Copy  // the new one, once made
	old      meta.Stamp // of the one that goes
	ok       bool
}

// even goes through all chunks and moves those that help. It says how many were
// moved, whether it is worth looking again soon, and whether there was reason
// to look.
func (t *term) even(evening *bool) (moved int, again, walked bool) {
	p, ok := t.settled()
	if !ok {
		return 0, false, false
	}
	drains := map[diskKey]uint64{}
	for _, s := range p.servers {
		if s.Draining {
			drains[diskKey{s.ID, ""}] = 0
		}
		for _, d := range s.DrainDisks {
			drains[diskKey{s.ID, d}] = 0
		}
	}
	asked, off := t.askedFor(), t.still()
	pl := t.planFrom(p)
	switch {
	case off && !asked || !pl.uneven(pl.stop):
		*evening = false
	case asked || pl.uneven(pl.start):
		*evening = true
	}
	defer func() {
		// Done, or no chunk can be moved any more.
		if asked && (!*evening || walked && moved == 0) {
			t.bal.mu.Lock()
			if t.bal.asked { // and not stopped meanwhile
				t.bal.asked, t.bal.ended = false, time.Now()
				t.bal.ends, t.bal.stuck = t.bal.moved-t.bal.asking, *evening
			}
			t.bal.mu.Unlock()
			t.log.Info("evened out the disks as asked", "disks", pl.describe())
		}
	}()
	t.note(pl, *evening)
	defer func() {
		if moved > 0 {
			t.log.Info("moved chunks between disks", "chunks", moved, "disks", pl.describe())
		}
	}()
	if !t.countDrains(drains) || !*evening && len(drains) == 0 {
		return 0, false, false
	}

	built := time.Now()
	var batch []*move
	var bytes int
	flush := func() bool {
		if len(batch) > 0 {
			n := t.moveAll(batch)
			moved, again = moved+n, again || n < len(batch)
			batch, bytes = nil, 0
		}
		if time.Since(built) < planAge {
			return true
		}
		if p, ok = t.settled(); !ok {
			return false
		}
		pl, built = t.planFrom(p), time.Now()
		if off = t.still(); off && !asked {
			*evening = false
		}
		if asked && !t.askedFor() { // stopped
			*evening = !off && pl.uneven(pl.start)
		}
		t.note(pl, *evening)
		return true
	}
	var after *meta.Hash
	for t.ctx.Err() == nil {
		var chunks []*meta.Chunk
		need := map[meta.Hash]needs{}
		if err := t.view(func(v *meta.View) error {
			chunks = v.Chunks(after, scanPage)
			for _, c := range chunks {
				need[c.Hash] = needsOf(v, c)
			}
			return nil
		}); err != nil {
			return moved, false, false
		}
		if len(chunks) == 0 {
			break
		}
		after = &chunks[len(chunks)-1].Hash
		for _, c := range chunks {
			if !c.Used() {
				continue
			}
			var on []diskKey
			var drain *diskKey
			var most meta.Copy
			var crowded float64
			healthy, allUp := map[string]bool{}, true
			for _, x := range c.Copies {
				k := diskKey{x.Server, x.Disk}
				on = append(on, k)
				at, s := p.of(x)
				if at != up {
					allUp = false
					continue
				}
				healthy[s.Machine] = true
				if v := s.crowding(x); v > crowded {
					most, crowded = x, v
				}
				if !s.Draining && s.leaving(x.Disk) {
					drain = &k
				}
			}
			x := need[c.Hash]
			n := x.n
			var may func(from, to diskKey) bool
			enough := len(healthy) >= n
			more := len(healthy) > n
			if x.wants != nil {
				var spots []meta.Spot
				var at []diskKey
				for _, y := range p.good(c) {
					if !y.s.Draining {
						spots, at = append(spots, y.s.spot(y.c.Disk)), append(at, diskKey{y.c.Server, y.c.Disk})
					}
				}
				now := x.fit(spots)
				enough, more = now.missing == 0, now.missing == 0 && len(spots) > len(now.used)
				strict := true
				may = func(from, to diskKey) bool {
					i, s := slices.Index(at, from), p.servers[to.server]
					if i < 0 || s == nil || slices.Contains(at, to) {
						return false
					}
					l := slices.Clone(spots)
					l[i] = s.spot(to.disk)
					then := x.fit(l)
					return !then.worse(now) || !strict && then.missing <= now.missing
				}
				if drain != nil && !more {
					// Off a disk being emptied it goes anywhere if there is no
					// room where it belongs.
					strict = slices.ContainsFunc(pl.tanks, func(k *tank) bool {
						return k.key != *drain && k.takes && !k.shut && k.total-k.used-float64(c.Size) >= margin && may(*drain, k.key)
					})
				}
			}
			if more {
				// One is to be removed, as the round over the chunks sees to.
				if k := pl.by[diskKey{most.Server, most.Disk}]; k != nil {
					k.used -= float64(c.Size)
				}
				continue
			}
			if drain == nil && (!*evening || !allUp || !enough) {
				continue
			}
			from, to := pl.move(c.Hash, float64(c.Size), on, drain, may)
			if from == nil {
				continue
			}
			if !t.claim(c.Hash) {
				again = true
				continue
			}
			batch = append(batch, &move{h: c.Hash, size: c.Size, from: from.key, to: to.key,
				within: from.machine == to.machine, drain: drain != nil})
			if bytes += int(c.Size); (len(batch) >= moveBatch || bytes >= moveBytes) && !flush() {
				return moved, false, false
			}
		}
		if len(drains) == 0 && (!*evening || !pl.uneven(pl.stop)) {
			break
		}
	}
	if !flush() || t.ctx.Err() != nil {
		return moved, false, false
	}
	// What is shown of a drain is kept fresh: a write that was under way may
	// have put something on it since.
	again = again || len(drains) > 0
	t.bal.mu.Lock()
	for _, until := range t.bal.refused {
		again = again || time.Now().Before(until)
	}
	t.bal.mu.Unlock()
	return moved, again, true
}

// countDrains counts what is on the disks and servers being drained.
func (t *term) countDrains(drains map[diskKey]uint64) bool {
	var after *meta.Hash
	for len(drains) > 0 {
		var chunks []*meta.Chunk
		if err := t.view(func(v *meta.View) error { chunks = v.Chunks(after, scanPage); return nil }); err != nil || t.ctx.Err() != nil {
			return false
		}
		if len(chunks) == 0 {
			break
		}
		after = &chunks[len(chunks)-1].Hash
		for _, c := range chunks {
			if !c.Used() {
				continue
			}
			for _, x := range c.Copies {
				for _, k := range []diskKey{{x.Server, ""}, {x.Server, x.Disk}} {
					if _, ok := drains[k]; ok {
						drains[k]++
					}
				}
			}
		}
	}
	t.bal.mu.Lock()
	t.bal.drains = drains
	t.bal.mu.Unlock()
	return true
}

// gone counts down for moves off disks being drained that are recorded.
func (t *term) gone(l []*move) {
	t.bal.mu.Lock()
	defer t.bal.mu.Unlock()
	for _, m := range l {
		for _, k := range []diskKey{{m.from.server, ""}, m.from} {
			if n := t.bal.drains[k]; m.drain && n > 0 {
				t.bal.drains[k] = n - 1
			}
		}
	}
}

// note says what there is to tell of evening out.
func (t *term) note(pl *plan, evening bool) {
	t.bal.mu.Lock()
	defer t.bal.mu.Unlock()
	t.bal.moving, t.bal.found, t.bal.left = evening, evening && t.bal.found, 0
	if t.bal.found { // and until then there may be nothing that can move
		t.bal.left = uint64(max(pl.excess(), 0))
	}
}

// claim takes a chunk for work on it, unless it is being worked on.
func (t *term) claim(h meta.Hash) bool {
	t.jobsMu.Lock()
	defer t.jobsMu.Unlock()
	if _, busy := t.jobs[h]; busy {
		return false
	}
	t.jobs[h] = false
	return true
}

// giveWay waits while chunks are being repaired or given their other copies,
// but not for ever.
func (t *term) giveWay() {
	for range 25 {
		t.jobsMu.Lock()
		late := len(t.late.on)
		t.jobsMu.Unlock()
		if late == 0 && len(t.repairs) == 0 || !sleep(t.ctx, 200*time.Millisecond) {
			return
		}
	}
}

// each runs fn for the moves that are still ok, some at a time.
func (t *term) each(l []*move, fn func(*move)) {
	slots := make(chan struct{}, t.m.cfg.Timing.Repairs)
	var wg sync.WaitGroup
	for _, m := range l {
		if !m.ok {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			fn(m)
		})
	}
	wg.Wait()
}

// moveAll makes the moves of a batch and says how many were made.
func (t *term) moveAll(l []*move) (moved int) {
	defer func() {
		for _, m := range l {
			t.done(m.h)
		}
	}()
	t.giveWay()
	for _, m := range l {
		m.ok = true
	}
	t.each(l, t.copyFor)
	t.settle(l)

	add := &meta.AddCopies{}
	for _, m := range l {
		if m.ok {
			add.Copies = append(add.Copies, meta.Receipt{Hash: m.h, Copy: m.cp})
			if m.within {
				add.Instead = append(add.Instead, m.old)
			}
		}
	}
	if len(add.Copies) == 0 || t.own(t.ctx, "copies-add", add, nil) != nil {
		return 0
	}
	t.bal.mu.Lock()
	for _, m := range l {
		if m.ok {
			t.bal.came = append(t.bal.came, change{m.to, float64(m.size), time.Now()})
		}
	}
	t.bal.mu.Unlock()

	// Between disks of one machine that was all. Between machines the old
	// copy goes now, as one too many.
	drop := &meta.Condemn{Items: t.keepers(l)}
	var within, between []*move
	for _, m := range l {
		switch {
		case m.ok && m.within:
			within = append(within, m)
		case m.ok:
			between = append(between, m)
		}
	}
	moved = len(within)
	t.gone(within)
	if len(drop.Items) > 0 {
		slices.SortFunc(drop.Items, func(a, b meta.CondemnItem) int { return cmp.Compare(a.Hash.String(), b.Hash.String()) })
		var n int
		if t.own(t.ctx, "condemn", drop, &n) == nil {
			moved += n
			// Which weren't isn't said: then the next count tells.
			if n == len(between) {
				t.gone(between)
			}
		}
	}
	t.bal.mu.Lock()
	t.bal.moved += uint64(moved)
	t.bal.found = t.bal.found || moved > 0
	t.bal.mu.Unlock()
	return moved
}

// copyFor makes the new copy of a move, and reads it back.
func (t *term) copyFor(m *move) {
	m.ok = false
	p, err := t.places()
	if err != nil {
		return
	}
	c, need := t.chunk(m.h)
	to := p.servers[m.to.server]
	if c == nil || to == nil || !to.mayTake(m.to.disk) {
		return
	}
	var from []meta.Address
	there := false
	for _, x := range c.Copies {
		at, s := p.of(x)
		source := x.Server == m.from.server && x.Disk == m.from.disk
		if source {
			there, m.old = true, x.Stamp
		}
		if !source && s != nil && s.Machine == to.Machine && (!need.shares() || x.Disk == m.to.disk) {
			return // one has come to that machine meanwhile
		}
		if at == up {
			a := meta.Address{ID: s.ID, Addr: s.Addr}
			if source {
				from = append([]meta.Address{a}, from...)
			} else {
				from = append(from, a)
			}
		}
	}
	pace := &t.bal.pace
	if m.drain {
		pace = &t.pace // asked for, as draining a server is
	}
	if !there || len(from) == 0 || !pace.take(t.ctx, int(c.Size)) {
		return
	}
	r := &wire.Pull{Epoch: t.epoch, Hash: m.h, From: from}
	r.Disk = m.to.disk
	if m.cp, err = t.pull(to, r, time.Minute); err == nil {
		m.ok = true
		return
	}
	t.refuse(m, err)
}

// refuse leaves a disk alone for a while that a copy couldn't be made on.
func (t *term) refuse(m *move, err error) {
	t.bal.mu.Lock()
	first := time.Now().After(t.bal.refused[m.to])
	t.bal.refused[m.to] = time.Now().Add(refuseFor)
	t.bal.mu.Unlock()
	if first && t.ctx.Err() == nil {
		t.log.Warn("moving a chunk, the disk is left alone for a while", "chunk", m.h, "to", m.to.server, "disk", m.to.disk, "error", err)
	}
}

// settle has the new copies flushed, once for each disk and not for each chunk,
// which is what consumer SSDs are slow at. Then they are read back.
func (t *term) settle(l []*move) {
	p, err := t.places()
	by := map[string][]*move{}
	for _, m := range l {
		if m.ok {
			by[m.to.server] = append(by[m.to.server], m)
		}
	}
	var wg sync.WaitGroup
	for id, l := range by {
		wg.Go(func() {
			var v *wire.Verified
			var s *server
			if err == nil {
				s = p.servers[id]
			}
			if s != nil {
				var items []wire.Item
				for _, m := range l {
					items = append(items, wire.Item{Hash: m.h, Copy: m.cp})
				}
				v = t.verifyAll(s, items, true)
			}
			for i, m := range l {
				if m.ok = v != nil && v.States[i] == wire.Good; !m.ok {
					t.refuse(m, nil)
				}
			}
		})
	}
	wg.Wait()
}

// verifyAll has a server read copies, and with sync flush the disks they are on
// before. It returns nil if that can't be relied on.
func (t *term) verifyAll(s *server, l []wire.Item, sync bool) *wire.Verified {
	var v wire.Verified
	if err := t.call(s.Addr, "/chunks/verify", time.Minute, &wire.Verify{Items: l, Sync: sync}, &v); err != nil || len(v.States) != len(l) || v.Synced != sync {
		return nil
	}
	return &v
}

// keepers reads the copies that are to stay once the old ones of these moves
// go, and says what can be condemned: the old copy of each move between machines
// for which enough others are good.
func (t *term) keepers(l []*move) (out []meta.CondemnItem) {
	p, err := t.places()
	if err != nil {
		return nil
	}
	type stay struct {
		drop meta.CondemnItem
		bad  bool
	}
	type look struct {
		of *stay
		c  wire.Item
	}
	var all []*stay
	by := map[string][]look{}
	for _, m := range l {
		if !m.ok || m.within {
			continue
		}
		c, need := t.chunk(m.h)
		if c == nil {
			continue
		}
		var stays []meta.Copy
		x := &stay{drop: meta.CondemnItem{Hash: m.h, Extra: true}}
		machines, found := map[string]bool{}, false
		var looks []look
		for _, cp := range c.Copies {
			if cp.Server == m.from.server && cp.Disk == m.from.disk {
				x.drop.Drop, found = cp.Stamp, true
				continue
			}
			at, s := p.of(cp)
			if at != up || s.Draining || need.wants == nil && (machines[s.Machine] || len(machines) >= need.n) {
				continue
			}
			machines[s.Machine] = true
			stays = append(stays, cp)
			x.drop.Keep = append(x.drop.Keep, cp.Stamp)
			if cp.Stamp != m.cp.Stamp { // the new one was read just now
				looks = append(looks, look{x, wire.Item{Hash: m.h, Copy: cp}})
			}
		}
		if !found || need.wants == nil && len(machines) < need.n || need.wants != nil && !t.enough(stays, c) {
			continue
		}
		all = append(all, x)
		for _, k := range looks {
			by[k.c.Copy.Server] = append(by[k.c.Copy.Server], k)
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for id, looks := range by {
		wg.Go(func() {
			var items []wire.Item
			for _, k := range looks {
				items = append(items, k.c)
			}
			v := t.verifyAll(p.servers[id], items, false)
			for i, k := range looks {
				if v != nil && v.States[i] == wire.Good {
					continue
				}
				mu.Lock()
				k.of.bad = true
				mu.Unlock()
				t.reportBad(&wire.Bad{Hash: k.c.Hash, Copy: k.c.Copy})
			}
		})
	}
	wg.Wait()
	for _, x := range all {
		if !x.bad {
			out = append(out, x.drop)
		}
	}
	return out
}

// enough says whether copies are enough for all that use a chunk.
func (t *term) enough(l []meta.Copy, c *meta.Chunk) (ok bool) {
	t.view(func(v *meta.View) error { ok = v.Enough(l, c); return nil })
	return ok
}

// forgive takes a server's disks into use again that a copy couldn't be made on.
func (t *term) forgive(server string) {
	t.bal.mu.Lock()
	defer t.bal.mu.Unlock()
	maps.DeleteFunc(t.bal.refused, func(k diskKey, _ time.Time) bool { return k.server == server })
}

// balanced fills in what is to be told of moving.
func (t *term) balanced(s *meta.Status) {
	t.bal.mu.Lock()
	defer t.bal.mu.Unlock()
	b := &s.Balance
	b.Off, b.Asked, b.Moving, b.Left, b.Moved = t.still(), t.bal.asked, t.bal.moving || t.bal.asked, t.bal.left, t.bal.moved
	if !t.bal.ended.IsZero() {
		b.Ended, b.Ends, b.Stuck = t.bal.ended.UnixNano(), t.bal.ends, t.bal.stuck
	}
	for _, x := range s.Servers {
		add := func(disk, path string) {
			n, known := t.bal.drains[diskKey{x.ID, disk}]
			b.Drains = append(b.Drains, meta.Drain{Server: x.ID, Disk: path, Left: n, Known: known})
		}
		if x.Draining {
			add("", "")
			t.statMu.Lock()
			seen := t.emptying[x.ID]
			t.statMu.Unlock()
			b.Drains[len(b.Drains)-1].Copied = seen && s.Repair.Leaving == 0 && s.Repair.Under == 0
		}
		for _, id := range x.DrainDisks {
			// One that was taken away is no longer told of.
			if i := slices.IndexFunc(x.Disks, func(d meta.Disk) bool { return d.ID == id }); i >= 0 {
				add(id, x.Disks[i].Path)
			}
		}
	}
}
