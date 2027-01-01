package master

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

func (t *term) scanSoon() {
	select {
	case t.scan <- struct{}{}:
	default:
	}
}

// cramped says whether a disk is full or may soon be.
func (t *term) cramped() bool {
	p, err := t.places()
	if err != nil {
		return false
	}
	for _, s := range p.servers {
		for _, d := range s.disks {
			if s.where == up && low(d.Free, d.Total) {
				return true
			}
		}
	}
	return false
}

// scanAfter is how long to wait after a round that took so long. With a full disk
// it is less, as what isn't used any more is wanted sooner.
func (t *term) scanAfter(took time.Duration) time.Duration {
	every := t.m.cfg.Timing.ScanEvery
	if t.cramped() {
		every = min(every, max(time.Minute, 10*took))
	}
	return every
}

// scanning goes through all chunks: now and then, and at once when something
// changed that matters to them.
func (t *term) scanning() {
	// Chunk servers get a moment to report first. One that comes only after the
	// round has begun counts as away for all of it, and its copies as missing.
	if !sleep(t.ctx, 3*time.Second) {
		return
	}
	for !t.allHere() {
		if !sleep(t.ctx, 200*time.Millisecond) {
			return
		}
	}
	last := ""
	for {
		sig, begun := t.signature(), time.Now()
		if err := t.round(); err != nil {
			t.log.Warn("looking through the chunks", "error", err)
			if !sleep(t.ctx, time.Second) {
				return
			}
			continue
		}
		last = sig
		ended := time.Now()
		took, asked := ended.Sub(begun), false
		// Looked at each time, as a disk may fill up while this waits.
		for !asked && time.Since(ended) < t.scanAfter(took) && t.signature() == last {
			select {
			case <-t.scan:
				asked = true
			case <-time.After(time.Second):
			case <-t.ctx.Done():
				return
			}
		}
		if t.ctx.Err() != nil {
			return
		}
	}
}

// allHere says whether all chunk servers have reported to this master, or had
// their time to.
func (t *term) allHere() bool {
	if time.Since(t.begun) > t.m.cfg.Timing.Up {
		return true
	}
	p, err := t.places()
	if err != nil {
		return false
	}
	for _, s := range p.servers {
		if s.where != up {
			return false
		}
	}
	return true
}

// signature changes when a chunk server or disk comes or goes, or one's
// purpose changes.
func (t *term) signature() string {
	p, err := t.places()
	if err != nil {
		return ""
	}
	var l []string
	for id, s := range p.servers {
		var disks []string
		for d := range s.disks {
			disks = append(disks, d)
		}
		slices.Sort(disks)
		l = append(l, fmt.Sprint(id, s.where, s.instance, s.Draining, s.DrainDisks, disks, s.Tags, s.DiskTags))
	}
	slices.Sort(l)
	return strings.Join(l, "|")
}

type diskKey struct{ server, disk string }

const scanPage = 1000

// round compares the records of all chunks with what is on the disks, and sees
// that each has the copies it should.
func (t *term) round() error {
	p, err := t.places()
	if err != nil {
		return err
	}
	// Disks to list. One that fails is left out for the rest of the round, and
	// its server isn't counted as checked.
	type lister struct {
		k      diskKey
		s      *server
		failed bool
		after  meta.Hash
	}
	var disks []*lister
	for _, s := range p.servers {
		if s.where != up {
			continue
		}
		for d := range s.disks {
			disks = append(disks, &lister{k: diskKey{s.ID, d}, s: s})
		}
	}
	st := tally{mended: &mended{}}
	var after *meta.Hash
	last := false
	var rescued int64
	for !last {
		var chunks []*meta.Chunk
		need, atOnce := map[meta.Hash]needs{}, map[meta.Hash]int{}
		archived, going := map[meta.Hash]bool{}, map[meta.Hash]bool{}
		var timing meta.Timing
		var now int64
		// The records first: what they had then must still be listed after.
		if err := t.view(func(v *meta.View) error {
			chunks = v.Chunks(after, scanPage)
			timing, now, rescued = v.Timing(), logNow(v), v.Info().Rescued
			for _, c := range chunks {
				need[c.Hash], atOnce[c.Hash] = needsOf(v, c), v.NeedNow(c)
				if v.Going(c) {
					going[c.Hash] = true
				}
				if v.Archived(c) {
					archived[c.Hash] = true
				}
			}
			return nil
		}); err != nil {
			return err
		}
		last = len(chunks) < scanPage
		var to meta.Hash
		if !last {
			to = chunks[len(chunks)-1].Hash
			after = &to
		}
		upTo := func(h meta.Hash) bool { return last || bytes.Compare(h[:], to[:]) <= 0 }

		// have is what the disks list in this range.
		var mu sync.Mutex
		have := map[meta.Hash]map[meta.Stamp]found{}
		var wg sync.WaitGroup
		for _, d := range disks {
			wg.Go(func() {
				for past := false; !past && !d.failed; {
					var l wire.ChunkList
					if err := t.call(d.s.Addr, "/chunks/list", 20*time.Second, &wire.ListChunks{Disk: d.k.disk, After: d.after, Max: scanPage}, &l); err != nil {
						d.failed = true
						t.log.Warn("listing a disk", "server", d.k.server, "disk", d.k.disk, "error", err)
						return
					}
					if len(l.Items) == 0 {
						return
					}
					mu.Lock()
					for _, i := range l.Items {
						// What is beyond this page is listed again after the
						// next records are read. Used now, it would lack what
						// was stored in between.
						if past = !upTo(i.Hash); past {
							break
						}
						if have[i.Hash] == nil {
							have[i.Hash] = map[meta.Stamp]found{}
						}
						have[i.Hash][i.Stamp] = found{Info: i, at: d.k}
						d.after = i.Hash
					}
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if err := t.ctx.Err(); err != nil {
			return err
		}
		listed := map[diskKey]bool{}
		for _, d := range disks {
			listed[d.k] = !d.failed
		}

		var lost, leftovers []meta.Receipt
		var unused []meta.Hash
		for _, c := range chunks {
			st.Scanned++
			on := have[c.Hash]
			keep := c.Copies[:0:0]
			for _, x := range c.Copies {
				at, s := p.of(x)
				_, there := on[x.Stamp]
				switch {
				case at == up && listed[diskKey{x.Server, x.Disk}] && !there:
					lost = append(lost, meta.Receipt{Hash: c.Hash, Copy: x})
					continue
				case at == away && s != nil && s.where == up && !s.unnamed && !named(s, x.Disk):
					// The server is here and has all its disks, and that isn't one.
					lost = append(lost, meta.Receipt{Hash: c.Hash, Copy: x})
					continue
				}
				delete(on, x.Stamp)
				keep = append(keep, x)
			}
			c.Copies = keep
			if !c.Used() {
				st.Unused++
				if now-c.Unused >= timing.Unused {
					unused = append(unused, c.Hash)
				}
				continue
			}
			if going[c.Hash] {
				st.Unused++ // all its copies go soon, so none is made or taken away
				continue
			}
			if archived[c.Hash] {
				st.Archived++
			}
			if x := need[c.Hash]; x.wants != nil {
				t.judgePlaced(p, c, x, atOnce[c.Hash], on, &st)
			} else {
				t.judge(p, c, x.n, atOnce[c.Hash], on, &st)
			}
		}
		// Whatever is still in have is in no record, or was added since.
		for h, on := range have {
			unknown := uint64(0)
			for s, i := range on {
				// What was stored after the copy that this cluster was rescued
				// from is all there is of it. Clocks may differ a little.
				if rescued > 0 && i.StoredAt < time.Unix(0, rescued).Add(time.Hour).UnixMilli() && now-rescued < int64(t.m.cfg.Timing.RescueWait) {
					unknown = uint64(i.Size)
					continue
				}
				if time.Since(time.UnixMilli(i.StoredAt)) > t.m.cfg.Timing.LeftoverWait {
					leftovers = append(leftovers, meta.Receipt{Hash: h, Copy: meta.Copy{Server: i.at.server, Disk: i.at.disk, Stamp: s}})
				}
			}
			if unknown > 0 {
				st.Unknown++
				st.UnknownBytes += unknown
			}
		}
		t.strike(p, lost)
		if len(unused) > 0 {
			if err := t.own(t.ctx, "condemn-unused", &meta.CondemnUnused{Hashes: unused}, nil); err != nil {
				return err
			}
		}
		if err := t.leftovers(leftovers); err != nil {
			return err
		}
	}

	st.LastRound = time.Now().UnixNano()
	t.statMu.Lock()
	st.Repairing, st.CopiesMade, st.CopiesCut, st.Placed, st.Damaged = t.stat.Repairing, t.stat.CopiesMade, t.stat.CopiesCut, t.stat.Placed, t.stat.Damaged
	first := rescued > 0 && t.stat.LastRound == 0
	t.stat, t.mended, t.emptying = st.RepairStatus, st.mended, map[string]bool{}
	for id, s := range p.servers {
		if s.Draining {
			t.emptying[id] = true
		}
	}
	t.statMu.Unlock()
	if first {
		t.log.Info("this cluster was rescued from a copy of its metadata. \"sennit repair damaged\" lists files whose content is gone",
			"chunks_without_a_copy", st.Lost, "chunks_not_known", st.Unknown, "bytes", st.UnknownBytes)
	}

	// A server all of whose disks were compared from start to end is checked.
	for _, s := range p.servers {
		whole := s.where == up && !s.checked && len(s.disks) > 0
		for _, d := range disks {
			whole = whole && !(d.k.server == s.ID && d.failed)
		}
		if whole {
			t.checked(s)
		}
	}
	return nil
}

type found struct {
	chunkstore.Info
	at diskKey
}

func named(s *server, disk string) bool {
	return slices.ContainsFunc(s.Disks, func(d meta.Disk) bool { return d.ID == disk })
}

func (t *term) checked(s *server) {
	t.mu.Lock()
	l := t.live[s.ID]
	same := l != nil && l.hello.Instance == s.instance
	t.mu.Unlock()
	if !same {
		return
	}
	rec := s.Server
	rec.Instance = s.instance
	if err := t.own(t.ctx, "server-put", &meta.PutServer{Server: rec}, nil); err != nil {
		return
	}
	t.mu.Lock()
	if l := t.live[s.ID]; l != nil && l.hello.Instance == s.instance {
		l.checked = true
	}
	t.mu.Unlock()
}

// strike takes copies off the records that their disk doesn't have. Each is
// looked for once more by itself.
func (t *term) strike(p *place, lost []meta.Receipt) {
	by := map[string][]meta.Receipt{}
	for _, r := range lost {
		by[r.Copy.Server] = append(by[r.Copy.Server], r)
	}
	for id, l := range by {
		s := p.servers[id]
		for part := range slices.Chunk(l, 500) {
			req := &wire.Verify{Look: true}
			for _, r := range part {
				req.Items = append(req.Items, wire.Item{Hash: r.Hash, Copy: r.Copy})
			}
			var v wire.Verified
			if err := t.call(s.Addr, "/chunks/verify", 30*time.Second, req, &v); err != nil || len(v.States) != len(part) {
				continue
			}
			var gone []meta.Receipt
			for i, r := range part {
				if v.States[i] == wire.Missing || !named(s, r.Copy.Disk) {
					gone = append(gone, r)
				}
			}
			if len(gone) == 0 {
				continue
			}
			t.log.Warn("copies are missing from a chunk server", "server", id, "copies", len(gone))
			if err := t.own(t.ctx, "copies-lose", &meta.LoseCopies{Copies: gone}, nil); err != nil {
				return
			}
			t.scanSoon()
		}
	}
}

func (t *term) leftovers(l []meta.Receipt) error {
	// Those condemned already are only waiting to be deleted.
	if err := t.view(func(v *meta.View) error {
		l = slices.DeleteFunc(l, func(r meta.Receipt) bool { return v.IsCondemned(r.Copy) })
		return nil
	}); err != nil {
		return err
	}
	for part := range slices.Chunk(l, 1000) {
		if err := t.own(t.ctx, "condemn-leftovers", &meta.CondemnLeftovers{Copies: part}, nil); err != nil {
			return err
		}
	}
	return nil
}

// tally is what a round counts.
type tally struct {
	meta.RepairStatus
	mended *mended
}

// mended are those that were counted in a round and have enough copies since. A
// round, and the time to the next one, can be long.
type mended struct{ under, leaving atomic.Int64 }

// short counts a chunk that has too few copies, or only with those on servers that
// are being emptied. What it returns is to be called once it has enough.
func (st *tally) short(p *place, c *meta.Chunk, need needs) (made func()) {
	if p.enough(c, need, true) {
		st.Leaving++
		return func() { st.mended.leaving.Add(1) }
	}
	st.Under++
	return func() { st.mended.under.Add(1) }
}

// repairStatus is what to tell of the last round, as it is by now.
func (t *term) repairStatus() meta.RepairStatus {
	t.statMu.Lock()
	defer t.statMu.Unlock()
	st := t.stat
	if m := t.mended; m != nil {
		st.Under -= min(uint64(m.under.Load()), st.Under)
		st.Leaving -= min(uint64(m.leaving.Load()), st.Leaving)
	}
	return st
}

// enough says whether a chunk has as many copies as it needs on servers that are
// up, with those on servers that are being emptied or without.
func (p *place) enough(c *meta.Chunk, need needs, leaving bool) bool {
	machines := map[string]bool{}
	var spots []meta.Spot
	for _, x := range c.Copies {
		if at, s := p.of(x); at == up && (leaving || !s.Draining) {
			machines[s.Machine] = true
			spots = append(spots, s.spot(x.Disk))
		}
	}
	if need.wants == nil {
		return len(machines) >= need.n
	}
	return need.fit(spots).missing == 0
}

// mend is repair for a chunk that was counted.
func (t *term) mend(h meta.Hash, made func()) {
	t.repair(h)
	if made == nil {
		return
	}
	p, err := t.places()
	if err != nil {
		return
	}
	if c, need := t.chunk(h); c != nil && p.enough(c, need, false) {
		made()
		if slices.ContainsFunc(c.Copies, func(x meta.Copy) bool { _, s := p.of(x); return s != nil && s.Draining }) {
			t.scanSoon() // what is on servers that are being emptied can go now
		}
	}
}

// judge decides what a chunk in use needs: need copies, of which atOnce were to
// be there when it was written. extra are copies of it that no
// record has. Copies on a server that was restarted count although it isn't
// checked yet: the round has just compared this one, and all else would copy
// everything there is on it whenever one restarts.
func (t *term) judge(p *place, c *meta.Chunk, need, atOnce int, extra map[meta.Stamp]found, st *tally) {
	healthy, waiting := map[string]bool{}, map[string]bool{}
	var good []meta.Copy
	for _, x := range c.Copies {
		at, s := p.of(x)
		if at == up {
			good = append(good, x)
		}
		if s == nil || s.Draining {
			continue
		}
		switch at {
		case up:
			healthy[s.Machine] = true
		case away:
			// Its server may be up with that disk missing: the wait is counted
			// from when this was first seen.
			if s.where == away || !t.diskGone(x, s) {
				waiting[s.Machine] = true
			}
		}
	}
	for m := range healthy {
		delete(waiting, m)
	}
	var made func() // counts one that has what it needs again
	if len(healthy) < need {
		if len(healthy) >= atOnce && t.isLate(c.Hash) {
			return // it was just written, and is being seen to
		}
		made = st.short(p, c, needs{n: need})
		if len(c.Copies) == 0 && len(extra) == 0 {
			st.Lost++
			if len(st.LostExamples) < 10 {
				st.LostExamples = append(st.LostExamples, c.Hash.String())
			}
			return
		}
	}
	switch {
	case len(healthy)+len(waiting) < need:
		// Adopting a copy that is there already costs less than making one.
		var maybe []meta.Copy
		for s, i := range extra {
			if srv := p.servers[i.at.server]; srv != nil && !healthy[srv.Machine] && !waiting[srv.Machine] && srv.mayTake(i.at.disk) {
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
	case len(healthy) >= need && len(good) > need:
		st.Over++
		t.job(c.Hash, func() { t.cut(c.Hash) })
	}
}

var (
	diskMu    sync.Mutex
	diskSince = map[diskKey]time.Time{}
)

// diskGone says whether a disk of a server that is up has been missing for
// longer than the wait, and not for maintenance.
func (t *term) diskGone(c meta.Copy, s *server) bool {
	if s.maintained {
		return false
	}
	k := diskKey{c.Server, c.Disk}
	diskMu.Lock()
	defer diskMu.Unlock()
	since, ok := diskSince[k]
	if !ok || since.Before(t.begun) {
		since = time.Now()
		diskSince[k] = since
	}
	return time.Since(since) > t.m.cfg.Timing.DownWait
}

// job runs fn with a chunk to itself, when there is a free slot.
func (t *term) job(h meta.Hash, fn func()) {
	t.jobsMu.Lock()
	_, busy := t.jobs[h]
	if !busy {
		t.jobs[h] = false
	}
	t.jobsMu.Unlock()
	if busy {
		return
	}
	done := func() { t.done(h) }
	select {
	case t.repairs <- struct{}{}:
	case <-t.ctx.Done():
		done()
		return
	}
	t.count(func(s *meta.RepairStatus) { s.Repairing++ })
	t.wg.Go(func() {
		defer func() {
			<-t.repairs
			done()
			t.count(func(s *meta.RepairStatus) { s.Repairing-- })
		}()
		fn()
	})
}

func (t *term) count(fn func(*meta.RepairStatus)) {
	t.statMu.Lock()
	fn(&t.stat)
	t.statMu.Unlock()
}

// chunk reads a chunk's record as it is now.
func (t *term) chunk(h meta.Hash) (c *meta.Chunk, need needs) {
	t.view(func(v *meta.View) error {
		if x, ok := v.Chunk(h); ok && x.Used() {
			c, need = x, needsOf(v, x)
		}
		return nil
	})
	return c, need
}

// adopt records a copy that a disk has and no record knows, if it is intact.
func (t *term) adopt(p *place, h meta.Hash, l []meta.Copy) bool {
	t.view(func(v *meta.View) error {
		l = slices.DeleteFunc(l, v.IsCondemned)
		return nil
	})
	for _, c := range l {
		if t.verify(p.servers[c.Server], h, c) != wire.Good {
			continue
		}
		t.log.Info("recording a copy that was found", "chunk", h, "server", c.Server)
		if t.own(t.ctx, "copies-add", &meta.AddCopies{Copies: []meta.Receipt{{Hash: h, Copy: c}}}, nil) == nil {
			t.scanSoon() // it may need more
			return true
		}
	}
	return false
}

// verify has a chunk server read a copy.
func (t *term) verify(s *server, h meta.Hash, c meta.Copy) wire.CopyState {
	var v wire.Verified
	if err := t.call(s.Addr, "/chunks/verify", 30*time.Second, &wire.Verify{Items: []wire.Item{{Hash: h, Copy: c}}, Prove: true}, &v); err != nil || len(v.States) != 1 {
		return wire.Unsure
	}
	if v.States[0] == wire.Good && (len(v.Receipts) != 1 || v.Receipts[0].Copy != c || t.m.receiptOf(&v.Receipts[0], s.ID, h) != nil) {
		return wire.Unsure
	}
	return v.States[0]
}

// repair makes the copies a chunk lacks.
func (t *term) repair(h meta.Hash) {
	p, err := t.places()
	if err != nil {
		return
	}
	c, need := t.chunk(h)
	if c == nil {
		return
	}
	from, to := t.lacks(p, c, need)
	for _, d := range to {
		s := d.s
		if !t.pace.take(t.ctx, int(c.Size)) {
			return
		}
		r := p.pull(t.epoch, h, from, s)
		r.Disk = d.disk
		cp, err := t.pull(s, r, time.Minute)
		if err != nil {
			t.log.Warn("making a copy", "chunk", h, "to", s.ID, "error", err)
			if meta.CodeOf(err) == meta.Full {
				return // the next round finds another place, or room there
			}
			for _, x := range c.Copies {
				t.reportBad(&wire.Bad{Hash: h, Copy: x}) // perhaps it is the source
			}
			return
		}
		if t.own(t.ctx, "copies-add", &meta.AddCopies{Copies: []meta.Receipt{{Hash: h, Copy: cp}}}, nil) == nil {
			t.count(func(s *meta.RepairStatus) { s.CopiesMade++ })
		}
	}
}

// pull is the request for a server to fetch a chunk. The second network is used
// if both have it.
func (p *place) pull(epoch uint64, h meta.Hash, from []meta.Address, to *server) *wire.Pull {
	r := &wire.Pull{Epoch: epoch, Hash: h, From: from}
	if to.second == "" {
		return r
	}
	for _, a := range from {
		if s := p.servers[a.ID]; s != nil && s.second != "" {
			if r.Second == nil {
				r.Second = map[string]string{}
			}
			r.Second[a.ID] = s.second
		}
	}
	return r
}

// dest is where a copy is to be made, on any disk of the server if none is named.
type dest struct {
	s    *server
	disk string
}

// lacks says where the copies that a chunk lacks can be made now, and from
// which servers.
func (t *term) lacks(p *place, c *meta.Chunk, need needs) (from []meta.Address, to []dest) {
	if need.wants != nil {
		return t.lacksPlaced(p, c, need)
	}
	not := map[string]bool{}
	counted := map[string]bool{}
	for _, x := range c.Copies {
		at, s := p.of(x)
		if s == nil || at == gone {
			continue
		}
		if at == up {
			from = append(from, meta.Address{ID: s.ID, Addr: s.Addr})
		}
		if at == up || s.where == away || !t.diskGone(x, s) {
			not[s.Machine] = true
			if !s.Draining {
				counted[s.Machine] = true
			}
		}
	}
	if len(from) == 0 || len(counted) >= need.n {
		return nil, nil
	}
	for _, s := range p.choose(c.Hash, need.n-len(counted), not, nil) {
		to = append(to, dest{s: s})
	}
	return from, to
}

// cut removes copies beyond those needed, after reading the ones that stay.
func (t *term) cut(h meta.Hash) {
	p, err := t.places()
	if err != nil {
		return
	}
	c, need := t.chunk(h)
	if c == nil {
		return
	}
	if need.wants != nil {
		keep, drop := t.cutPlaced(p, c, need)
		t.condemn(h, keep, drop)
		return
	}
	// Those to go come last: on servers and disks being emptied, then on the
	// fullest.
	good := p.good(c)
	var keep []meta.Stamp
	machines := map[string]bool{}
	var drop []meta.Copy
	for _, x := range good {
		if len(machines) >= need.n || x.s.Draining || machines[x.s.Machine] {
			drop = append(drop, x.c)
			continue
		}
		if !t.pace.take(t.ctx, int(c.Size)) {
			return
		}
		switch t.verify(x.s, h, x.c) {
		case wire.Good:
			machines[x.s.Machine] = true
			keep = append(keep, x.c.Stamp)
		case wire.Corrupt, wire.Missing:
			t.reportBad(&wire.Bad{Hash: h, Copy: x.c})
		}
	}
	if len(machines) >= need.n {
		t.condemn(h, keep, drop)
	}
}

// condemn gives copies up, as those in keep were read and are good.
func (t *term) condemn(h meta.Hash, keep []meta.Stamp, drop []meta.Copy) {
	if len(keep) == 0 || len(drop) == 0 {
		return
	}
	r := &meta.Condemn{}
	for _, x := range drop {
		r.Items = append(r.Items, meta.CondemnItem{Hash: h, Drop: x.Stamp, Keep: keep, Extra: true})
	}
	var n int
	if err := t.own(t.ctx, "condemn", r, &n); err == nil {
		t.count(func(s *meta.RepairStatus) { s.CopiesCut += uint64(n) })
	}
}

func (t *term) reportBad(b *wire.Bad) {
	select {
	case t.bad <- *b:
	default:
	}
}

// checkBad looks into reports of bad copies. A report alone changes nothing.
func (t *term) checkBad() {
	for {
		var b wire.Bad
		select {
		case b = <-t.bad:
		case <-t.ctx.Done():
			return
		}
		if t.pace.take(t.ctx, 1<<20) {
			t.checkOne(b)
		}
	}
}

func (t *term) checkOne(b wire.Bad) {
	p, err := t.places()
	if err != nil {
		return
	}
	c, _ := t.chunk(b.Hash)
	if c == nil || !slices.ContainsFunc(c.Copies, func(x meta.Copy) bool { return x.Stamp == b.Copy.Stamp }) {
		return
	}
	at, s := p.of(b.Copy)
	if at != up {
		return
	}
	switch t.verify(s, b.Hash, b.Copy) {
	case wire.Missing:
		t.log.Warn("a copy is missing", "chunk", b.Hash, "server", s.ID)
		t.own(t.ctx, "copies-lose", &meta.LoseCopies{Copies: []meta.Receipt{{Hash: b.Hash, Copy: b.Copy}}}, nil)
	case wire.Corrupt:
		// It is given up only for one that was just read and is good.
		var keep []meta.Stamp
		for _, x := range c.Copies {
			if at, o := p.of(x); x.Stamp != b.Copy.Stamp && at == up && t.verify(o, b.Hash, x) == wire.Good {
				keep = append(keep, x.Stamp)
			}
		}
		if len(keep) == 0 {
			t.log.Error("a damaged copy is the only one within reach, and is kept", "chunk", b.Hash, "server", s.ID)
			t.foundDamage(b.Copy, true)
			return
		}
		t.log.Warn("a copy is damaged and will be replaced", "chunk", b.Hash, "server", s.ID)
		t.foundDamage(b.Copy, false)
		t.own(t.ctx, "condemn", &meta.Condemn{Items: []meta.CondemnItem{{Hash: b.Hash, Drop: b.Copy.Stamp, Keep: keep, Bad: true}}}, nil)
	default:
		return
	}
	t.job(b.Hash, func() { t.repair(b.Hash) })
}

// forget takes a chunk server that is gone for good off the records, if every
// chunk on it has enough copies elsewhere.
func (t *term) forget(ctx context.Context, id string) error {
	p, err := t.places()
	if err != nil {
		return err
	}
	s := p.servers[id]
	if s == nil {
		return &meta.Error{Code: meta.NoEntry, Text: "chunk server " + id}
	}
	if s.where == up {
		return &meta.Error{Code: meta.Invalid, Text: "chunk server " + id + " is up: stop it first"}
	}
	var after *meta.Hash
	var on []meta.Receipt
	short := 0
	for {
		var l []*meta.Chunk
		if err := t.view(func(v *meta.View) error {
			l = v.Chunks(after, 2000)
			for _, c := range l {
				had := len(on)
				var others []meta.Copy
				for _, x := range c.Copies {
					if w, _ := p.of(x); x.Server == id {
						on = append(on, meta.Receipt{Hash: c.Hash, Copy: x})
					} else if w == up {
						others = append(others, x)
					}
				}
				if len(on) > had && c.Used() && !v.Enough(others, c) {
					short++
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if len(l) == 0 {
			break
		}
		after = &l[len(l)-1].Hash
	}
	only := 0 // what is nowhere else
	if err := t.view(func(v *meta.View) error {
		for _, j := range v.Journals() {
			if slices.Contains(j.Servers, id) && !slices.ContainsFunc(j.Servers, func(x string) bool { return x != id && p.servers[x] != nil && p.servers[x].where == up }) {
				only++
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if only > 0 {
		return &meta.Error{Code: meta.NotEmpty, Text: fmt.Sprintf("the last changes of %d files are on %s and on no server that is up", only, id)}
	}
	if short > 0 {
		return &meta.Error{Code: meta.NotEmpty, Text: fmt.Sprintf("%d chunks on %s don't have enough copies elsewhere yet", short, id)}
	}
	for part := range slices.Chunk(on, 1000) {
		if err := t.own(ctx, "copies-lose", &meta.LoseCopies{Copies: part}, nil); err != nil {
			return err
		}
	}
	t.mu.Lock()
	delete(t.live, id)
	t.mu.Unlock()
	return nil
}
