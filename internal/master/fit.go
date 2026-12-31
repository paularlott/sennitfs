package master

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// Chunks whose copies belong on certain disks, or share machines as there are
// too few, are seen to here. For all others it is enough to count machines.

// needs is what the buckets using a chunk ask for.
type needs struct {
	n     int           // copies
	wants []meta.Demand // nil if any disks on n machines will do
}

func needsOf(v *meta.View, c *meta.Chunk) needs {
	x := needs{n: v.Need(c)}
	if w := v.Wants(c); slices.ContainsFunc(w, func(d meta.Demand) bool { return !d.Plain() }) {
		x.wants = w
	}
	return x
}

// shares says whether copies may be on one machine.
func (x needs) shares() bool {
	return slices.ContainsFunc(x.wants, func(d meta.Demand) bool { return d.Spread < meta.Total(d.Groups) })
}

// fitted is how copies on some disks meet what is asked for.
type fitted struct {
	used           map[int]bool // by place in the list: these are to stay
	missing, wrong int
}

func (f fitted) worse(than fitted) bool {
	return f.missing > than.missing || f.missing == than.missing && f.wrong > than.wrong
}

// fit matches copies with all that is asked for. A copy counts for every bucket
// that uses the chunk, so those needed for one are used first for the next.
func (x needs) fit(spots []meta.Spot) fitted {
	f := fitted{used: map[int]bool{}}
	order := make([]int, len(spots))
	for i := range order {
		order[i] = i
	}
	for _, w := range x.wants {
		slices.SortStableFunc(order, func(a, b int) int {
			switch {
			case f.used[a] == f.used[b]:
				return cmp.Compare(a, b)
			case f.used[a]:
				return -1
			}
			return 1
		})
		l := make([]meta.Spot, len(spots))
		for k, i := range order {
			l[k] = spots[i]
		}
		r := w.Fit(l)
		f.missing, f.wrong = max(f.missing, r.Missing()), max(f.wrong, r.Wrong())
		at := order
		order = slices.Clone(order)
		for i := range r.Slots {
			if k := max(r.Right[i], r.Other[i]); k >= 0 {
				f.used[at[k]] = true
			}
		}
	}
	return f
}

// spot is where a copy is.
func (s *server) spot(disk string) meta.Spot {
	return meta.Spot{Server: s.ID, Disk: disk, Machine: s.Machine, Tags: s.TagsOf(disk)}
}

// disksFor are the disks that a chunk can be put on now, the best first.
func (p *place) disksFor() (l []meta.Taker) {
	for _, s := range p.servers {
		for id, d := range s.disks {
			if s.mayTake(id) && d.Free >= p.least {
				l = append(l, meta.Taker{Address: meta.Address{ID: s.ID, Addr: s.Addr, Disk: id}, Machine: s.Machine, Free: d.Free, Tags: s.TagsOf(id)})
			}
		}
	}
	// In a fixed order, for the same choice each time.
	slices.SortFunc(l, func(a, b meta.Taker) int { return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Disk, b.Disk)) })
	return l
}

func (p *place) spotsFor(h meta.Hash) (l []meta.Spot) {
	for _, t := range meta.Ranked(h, p.disksFor()) {
		l = append(l, meta.Spot{Server: t.ID, Disk: t.Disk, Machine: t.Machine, Tags: t.Tags})
	}
	return l
}

// held is a copy that is there.
type held struct {
	c meta.Copy
	s *server
}

// good are the copies that are there, the best places first.
func (p *place) good(c *meta.Chunk) (l []held) {
	for _, x := range c.Copies {
		if at, s := p.of(x); at == up {
			l = append(l, held{x, s})
		}
	}
	slices.SortStableFunc(l, func(a, b held) int { return cmp.Compare(a.s.crowding(a.c), b.s.crowding(b.c)) })
	return l
}

// allotted is allocate for one chunk of a bucket with places of its own.
func (p *place) allotted(d meta.Demand, n int, w *meta.Want, c *meta.Chunk) ([]meta.Address, bool) {
	var have []meta.Spot
	recorded := map[string]bool{}
	for _, x := range w.Have {
		if s := p.servers[x.Server]; s != nil {
			have = append(have, s.spot(x.Disk))
		}
	}
	if c != nil && !w.Force {
		for _, x := range c.Copies {
			at, s := p.of(x)
			if s != nil {
				recorded[s.Machine] = true
			}
			if at == up && s.checked && !slices.Contains(w.Avoid, s.ID) {
				have = append(have, s.spot(x.Disk))
			}
		}
	}
	disks := p.disksFor()
	// A second copy on a machine with a recorded one might not count, and one
	// that just failed is better than none.
	for _, not := range []func(meta.Taker) bool{
		func(t meta.Taker) bool { return recorded[t.Machine] || slices.Contains(w.Avoid, t.ID) },
		func(t meta.Taker) bool { return slices.Contains(w.Avoid, t.ID) },
	} {
		if l, all := d.Place(w.Hash, slices.DeleteFunc(slices.Clone(disks), not), n, have); all {
			return l, true
		}
	}
	return d.Place(w.Hash, disks, n, have)
}

// judgePlaced is judge for a chunk that has places of its own.
func (t *term) judgePlaced(p *place, c *meta.Chunk, need needs, atOnce int, extra map[meta.Stamp]found, st *tally) {
	good := p.good(c)
	var healthy, all []meta.Spot
	for _, x := range good {
		if !x.s.Draining {
			healthy = append(healthy, x.s.spot(x.c.Disk))
		}
	}
	all = healthy[:len(healthy):len(healthy)]
	for _, x := range c.Copies {
		if at, s := p.of(x); at == away && !s.Draining && (s.where == away || !t.diskGone(x, s)) {
			all = append(all, s.spot(x.Disk))
		}
	}
	now := need.fit(healthy)
	var made func()
	if now.missing > 0 {
		if len(healthy) >= atOnce && t.isLate(c.Hash) {
			return
		}
		made = st.short(p, c, need)
		if len(c.Copies) == 0 && len(extra) == 0 {
			st.Lost++
			if len(st.LostExamples) < 10 {
				st.LostExamples = append(st.LostExamples, c.Hash.String())
			}
			return
		}
	}
	machines := map[string]bool{}
	for i := range now.used {
		machines[healthy[i].Machine] = true
	}
	if len(machines) < len(now.used) {
		st.Sharing++
	}
	if now.wrong > 0 {
		st.Misplaced++
	}
	switch {
	case need.fit(all).missing > 0:
		var maybe []meta.Copy
		for s, i := range extra {
			if srv := p.servers[i.at.server]; srv != nil && srv.mayTake(i.at.disk) {
				maybe = append(maybe, meta.Copy{Server: i.at.server, Disk: i.at.disk, Stamp: s})
			}
		}
		if len(good) > 0 || len(maybe) > 0 {
			t.job(c.Hash, func() {
				if !t.adopt(p, c.Hash, maybe) {
					t.mend(c.Hash, made)
				}
			})
		}
	case now.missing > 0:
	// What is too much first, as it can be in the way.
	case len(good) > len(now.used):
		st.Over++
		t.job(c.Hash, func() {
			t.cut(c.Hash)
			if now.wrong > 0 {
				t.place(c.Hash)
			}
		})
	case now.wrong > 0 && need.fit(append(healthy[:len(healthy):len(healthy)], p.spotsFor(c.Hash)...)).wrong < now.wrong:
		t.place(c.Hash)
	}
}

// lacksPlaced is lacks for a chunk that has places of its own.
func (t *term) lacksPlaced(p *place, c *meta.Chunk, need needs) (from []meta.Address, to []dest) {
	var have []meta.Spot
	for _, x := range p.good(c) {
		from = append(from, meta.Address{ID: x.s.ID, Addr: x.s.Addr})
		if !x.s.Draining {
			have = append(have, x.s.spot(x.c.Disk))
		}
	}
	for _, x := range c.Copies {
		if at, s := p.of(x); at == away && !s.Draining && (s.where == away || !t.diskGone(x, s)) {
			have = append(have, s.spot(x.Disk))
		}
	}
	missing := need.fit(have).missing
	if len(from) == 0 || missing == 0 {
		return nil, nil
	}
	// Only those that are missing. One on a machine that has a copy would go for
	// that one, which is a move, and needs the care of one.
	spots := have[:len(have):len(have)]
	for _, s := range p.spotsFor(c.Hash) {
		if need.shares() || !slices.ContainsFunc(have, func(h meta.Spot) bool { return h.Machine == s.Machine }) {
			spots = append(spots, s)
		}
	}
	for _, i := range slices.Sorted(maps.Keys(need.fit(spots).used)) {
		if i >= len(have) && len(to) < missing {
			to = append(to, dest{p.servers[spots[i].Server], spots[i].Disk})
		}
	}
	return from, to
}

// cutPlaced is cut for a chunk that has places of its own.
func (t *term) cutPlaced(p *place, c *meta.Chunk, need needs) (keep []meta.Stamp, drop []meta.Copy) {
	good := p.good(c)
	var spots []meta.Spot
	for _, x := range good {
		if !x.s.Draining {
			spots = append(spots, x.s.spot(x.c.Disk))
		}
	}
	f := need.fit(spots)
	if f.missing > 0 {
		return nil, nil
	}
	i := -1
	for _, x := range good {
		if !x.s.Draining {
			i++
		}
		if x.s.Draining || !f.used[i] {
			drop = append(drop, x.c)
			continue
		}
		if !t.pace.take(t.ctx, int(c.Size)) {
			return nil, nil
		}
		switch t.verify(x.s, c.Hash, x.c) {
		case wire.Good:
			keep = append(keep, x.c.Stamp)
		case wire.Corrupt, wire.Missing:
			t.reportBad(&wire.Bad{Hash: c.Hash, Copy: x.c})
			return nil, nil
		default:
			return nil, nil
		}
	}
	return keep, drop
}

// ---- moving copies to where they belong

const placeMost = 200_000 // chunks remembered: the next round finds the others

type toPlace struct {
	todo   []meta.Hash
	in     map[meta.Hash]bool
	missed bool
	wake   chan struct{}
}

func newToPlace() toPlace {
	return toPlace{in: map[meta.Hash]bool{}, wake: make(chan struct{}, 1)}
}

// place has a chunk's copies moved to where they belong.
func (t *term) place(l ...meta.Hash) {
	t.jobsMu.Lock()
	defer t.jobsMu.Unlock()
	for _, h := range l {
		if t.toPlace.in[h] {
			continue
		}
		if len(t.toPlace.todo) >= placeMost {
			t.toPlace.missed = true
			break
		}
		t.toPlace.in[h] = true
		t.toPlace.todo = append(t.toPlace.todo, h)
	}
	select {
	case t.toPlace.wake <- struct{}{}:
	default:
	}
}

// placing makes these moves. They are made as those that even out the disks: the
// old copy goes only once the new one is on the disk and was read back.
func (t *term) placing() {
	for {
		t.jobsMu.Lock()
		q := &t.toPlace
		n := min(len(q.todo), moveBatch)
		l := slices.Clone(q.todo[:n])
		if q.todo = q.todo[n:]; len(q.todo) == 0 {
			q.todo = nil
		}
		for _, h := range l {
			delete(q.in, h)
		}
		scan := n == 0 && q.missed
		if scan {
			q.missed = false
		}
		t.jobsMu.Unlock()
		if scan {
			t.scanSoon()
		}
		if n == 0 {
			select {
			case <-t.toPlace.wake:
				continue
			case <-t.ctx.Done():
				return
			}
		}
		p, err := t.places()
		if err != nil {
			t.log.Warn("moving chunks to where they belong", "error", err)
			if !sleep(t.ctx, time.Second) {
				return
			}
			continue
		}
		var batch []*move
		bytes, moved, right := 0, 0, uint64(0)
		flush := func() {
			if len(batch) > 0 {
				moved += t.moveAll(batch)
				for _, m := range batch {
					if m.ok && m.more {
						t.place(m.h)
					} else if m.ok {
						right++
					}
				}
			}
			batch, bytes = nil, 0
		}
		for _, h := range l {
			m := t.rightful(p, h)
			if m == nil || !t.claim(h) {
				continue
			}
			batch = append(batch, m)
			if bytes += int(m.size); bytes >= moveBytes {
				flush()
			}
		}
		flush()
		t.count(func(s *meta.RepairStatus) {
			s.Placed += uint64(moved)
			s.Misplaced -= min(s.Misplaced, right) // the next round counts again
		})
		if t.ctx.Err() != nil {
			return
		}
	}
}

// rightful is the next move that brings a copy of a chunk to where it belongs.
func (t *term) rightful(p *place, h meta.Hash) *move {
	c, need := t.chunk(h)
	if c == nil || need.wants == nil {
		return nil
	}
	var have []meta.Spot
	var at []held
	for _, x := range p.good(c) {
		if !x.s.Draining {
			have, at = append(have, x.s.spot(x.c.Disk)), append(at, x)
		}
	}
	now := need.fit(have)
	if now.missing > 0 || now.wrong == 0 {
		return nil
	}
	t.bal.mu.Lock()
	refused := maps.Clone(t.bal.refused)
	t.bal.mu.Unlock()
	spots := have[:len(have):len(have)]
	for _, s := range p.spotsFor(h) {
		if !time.Now().Before(refused[diskKey{s.Server, s.Disk}]) {
			spots = append(spots, s)
		}
	}
	best := need.fit(spots)
	if best.missing > 0 || best.wrong >= now.wrong {
		return nil
	}
	// The copy on a machine is the one to make way for another there.
	free := func(from, to int) bool {
		return need.shares() || !slices.ContainsFunc(have, func(s meta.Spot) bool { return s.Machine == spots[to].Machine && s.Disk != have[from].Disk })
	}
	// A place that is used then for one that isn't. Now and then a copy has to
	// make room before another can go where it belongs.
	for _, steps := range []int{1, 2} {
		for to := len(have); to < len(spots); to++ {
			for from := range have {
				if !best.used[to] || steps == 1 && best.used[from] || !free(from, to) || !need.helps(have, from, spots, to, now, steps) {
					continue
				}
				return &move{h: h, size: c.Size, from: diskKey{at[from].c.Server, at[from].c.Disk}, to: diskKey{spots[to].Server, spots[to].Disk},
					within: have[from].Machine == spots[to].Machine, more: now.wrong > 1 || steps > 1}
			}
		}
	}
	return nil
}

// helps says whether moving a copy has fewer at a wrong place, by itself or
// with another move after it.
func (x needs) helps(have []meta.Spot, from int, spots []meta.Spot, to int, now fitted, steps int) bool {
	after := slices.Clone(have)
	after[from] = spots[to]
	then := x.fit(after)
	if then.missing > now.missing || then.wrong > now.wrong {
		return false
	}
	if then.wrong < now.wrong {
		return true
	}
	if steps > 1 {
		for to := len(have); to < len(spots); to++ {
			for from := range after {
				if !slices.ContainsFunc(after, func(s meta.Spot) bool { return s.Server == spots[to].Server && s.Disk == spots[to].Disk }) &&
					x.helps(after, from, spots, to, now, 1) {
					return true
				}
			}
		}
	}
	return false
}
