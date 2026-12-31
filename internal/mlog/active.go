package mlog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// epochSlots is how many masters can be told apart by their epochs, in all the
// time of a cluster. It is a multiple of the 64 of 0.1.0.
const epochSlots = 1 << 16

// maxNumber is the highest number of a master.
const maxNumber = epochSlots - 1

// nextEpoch returns this master's lowest epoch above e. No other master ever
// uses it.
func (n *Node) nextEpoch(e uint64) uint64 {
	return (e/epochSlots+1)*epochSlots + uint64(n.hs.Number)
}

// head begins a request to another master. mu is held.
func (n *Node) head(epoch uint64) Head {
	h := Head{From: n.self(), Epoch: epoch}
	if k := n.known(); len(k) > 0 {
		h.Cluster, h.Founders = k[0].Set.Cluster, k[0].Set.Founders
	}
	return h
}

func (n *Node) self() Member { return Member{n.hs.Number, n.cfg.ID, n.cfg.Addr} }

// to is h for one master.
func (h Head) to(m Member) Head { h.To = m.Number; return h }

// meet has the term look after everybody it should: all in the sets that count,
// and those that are to be added. mu is held.
func (n *Node) meet(t *term) {
	k := n.known()
	for _, m := range k.others(n.hs.Number) {
		p := t.peers[m.Number]
		if p == nil {
			p = &peer{Member: m, heard: time.Now(), kick: make(chan struct{}, 1)}
			t.peers[m.Number] = p
			if t.start > 0 {
				n.spawn(func() { n.replicate(t, p) })
			}
		}
		if p.learner != 0 {
			p.learner, p.heard = 0, time.Now()
		}
		p.Member = m
	}
	for num, p := range t.peers {
		if p.learner == 0 && !k.has(num) && p.gone.IsZero() {
			p.gone = time.Now()
		}
	}
}

// leaves says whether p needs nothing more from this term. mu is held.
func (n *Node) leaves(t *term, p *peer) bool {
	over := p.learner != 0 && time.Since(p.wanted) > time.Minute ||
		!p.gone.IsZero() && time.Since(p.gone) > 10*time.Second
	if over {
		delete(t.peers, p.Number)
	}
	return over
}

// Activate makes this master the active one, if a majority lets it. It returns
// once every acknowledged change is in its log and committed under its epoch.
func (n *Node) Activate(ctx context.Context) error {
	n.mu.Lock()
	if err := n.canLead(); err != nil {
		defer n.mu.Unlock()
		return err
	}
	if n.term != nil {
		defer n.mu.Unlock()
		if n.mode == modeActive {
			return nil
		}
		return errors.New("already taking over")
	}
	epoch := n.nextEpoch(max(n.promised.Load(), n.seen))
	if epoch <= max(n.promised.Load(), n.seen) {
		// 2^48 takeovers don't happen, but a damaged number could be that high.
		// Beginning again from below would undo what epochs are for.
		n.mu.Unlock()
		return errors.New("there is no higher epoch left: a master must have a damaged one")
	}
	if err := n.promiseLocked(epoch); err != nil {
		n.mu.Unlock()
		return err
	}
	t := &term{epoch: epoch, peers: map[uint32]*peer{}, queue: make(chan *waiter, 1024)}
	t.ctx, t.cancel = context.WithCancel(n.ctx)
	n.term, n.mode, n.leader = t, modeTaking, n.self()
	n.meet(t)
	n.mu.Unlock()

	err := n.takeOver(ctx, t)
	if err != nil {
		n.stepDown(t, "taking over failed: "+err.Error())
		return err
	}
	return nil
}

func (n *Node) takeOver(ctx context.Context, t *term) error {
	// 1. A majority promises this epoch, and says what it has.
	type promise struct {
		peer Member
		resp *PrepareResp
	}
	pctx, cancel := context.WithTimeout(ctx, n.cfg.RequestTimeout)
	defer cancel()
	n.mu.Lock()
	head, has, sets := n.head(t.epoch), n.cfg.Storage.Last(), n.known()
	peers := n.others(sets)
	n.mu.Unlock()
	answers := make(chan promise, len(peers))
	for _, p := range peers {
		if !n.spawn(func() {
			r, err := n.cfg.Transport.Prepare(pctx, p, &PrepareReq{Head: head.to(p), Last: has})
			if err != nil {
				r = nil
			}
			answers <- promise{p, r}
		}) {
			return ErrStopped
		}
	}
	promised := map[uint32]promise{}
	enough := func(s Sets) bool {
		return s.quorum(func(num uint32) bool { _, ok := promised[num]; return ok || num == head.From.Number })
	}
	var none error
	for got := 0; none == nil && !enough(sets); got++ {
		if got == len(peers) {
			none = errors.New("no majority promised")
			break
		}
		select {
		case a := <-answers:
			if a.resp == nil {
				continue
			}
			if a.resp.Promised > t.epoch {
				n.sawEpoch(a.resp.Promised)
				return errBehind
			}
			if a.resp.OK {
				promised[a.peer.Number] = a
			}
		case <-pctx.Done():
			none = errors.New("no majority promised in time")
		case <-t.ctx.Done():
			return errBehind
		}
	}

	// 2. Those promises still stand, all of them at once. One given by a master
	// that has since lost its disk doesn't: it no longer knows of it.
	for _, p := range promised {
		if none != nil {
			break
		}
		// With all of the time a request has: the promise may have taken most of it.
		cctx, cancel := context.WithTimeout(ctx, n.cfg.RequestTimeout)
		r, err := n.cfg.Transport.Confirm(cctx, p.peer, &ConfirmReq{head.to(p.peer)})
		cancel()
		if err != nil {
			return fmt.Errorf("confirming %s's promise: %w", p.peer.ID, err)
		}
		if !r.OK || r.Promised != t.epoch {
			return errBehind
		}
	}

	// 3. Take the newest log among them. Without a majority too: the masters may
	// be others by now, and that log says so.
	n.mu.Lock()
	best := n.cfg.Storage.Last()
	n.mu.Unlock()
	var from Member
	for _, p := range promised {
		if best.Less(p.resp.Last) {
			best, from = p.resp.Last, p.peer
		}
	}
	if from.ID != "" {
		if err := n.copyLog(ctx, t, from, best); err != nil {
			return fmt.Errorf("copying the log from %s: %w", from.ID, err)
		}
	}
	if none != nil {
		return none
	}

	// 4. Start the epoch with an entry of its own. Once a majority has that,
	// all before it is committed.
	n.mu.Lock()
	if n.term != t {
		n.mu.Unlock()
		return errBehind
	}
	last := n.cfg.Storage.Last()
	if last != best {
		n.mu.Unlock()
		return fmt.Errorf("log ends at %v, not %v", last, best)
	}
	// The log that was copied may say that the masters are others than those
	// that were asked.
	err := n.canLead()
	if err == nil && !enough(n.known()) {
		err = errors.New("the masters have changed: asking the new ones next time")
	}
	if err != nil {
		n.mu.Unlock()
		return err
	}
	first := Entry{Index: last.Index + 1, Epoch: t.epoch}
	if s := n.known()[0]; s.Set.Cluster == "" && len(n.known()) == 1 {
		// From here on the log says who the masters are.
		s.Set.Cluster = newCluster(0)
		first.Set, first.Data = true, s.Set.encode()
	}
	if err := n.write([]Entry{first}); err != nil {
		n.mu.Unlock()
		return err
	}
	n.meet(t)
	t.start, n.from = first.Index, last
	for _, p := range t.peers {
		n.spawn(func() { n.replicate(t, p) })
	}
	n.advanceLocked(t)
	n.mu.Unlock()

	wctx, cancel2 := context.WithTimeout(ctx, 2*n.cfg.RequestTimeout)
	defer cancel2()
	if err := n.waitApplied(wctx, t, t.start); err != nil {
		return err
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	if n.term != t {
		return errBehind
	}
	if !n.spawn(func() { n.propose(t) }) {
		return ErrStopped
	}
	n.mode = modeActive
	n.log.Info("active", "epoch", t.epoch, "at", n.cfg.Storage.Last(), "copied_from", from.ID)
	return nil
}

// write adds entries to the log and takes in the sets among them. mu is held.
func (n *Node) write(entries []Entry) error {
	err := n.cfg.Storage.Append(entries)
	if err == nil {
		err = n.noteSets(entries)
	}
	if err != nil {
		return n.failLocked(err)
	}
	return nil
}

func (n *Node) sawEpoch(e uint64) {
	n.mu.Lock()
	n.seen = max(n.seen, e)
	n.mu.Unlock()
}

// copyLog makes this log equal to peer's, which ends at best and can't change
// while its promise of this epoch stands. Without a term it is for a master that
// recovers: the log may go on past best, and it is given up when somebody else
// writes to this one meanwhile.
func (n *Node) copyLog(ctx context.Context, t *term, peer Member, best Position) error {
	s := n.cfg.Storage
	req := &FetchReq{Recovering: t == nil}
	n.mu.Lock()
	if t != nil {
		req.Head = n.head(t.epoch).to(peer)
	} else {
		req.Head = n.head(uint64(n.hs.Number)).to(peer)
		req.Cluster, req.Founders = n.joining.Cluster, n.joining.Founders
	}
	prev, last := s.Last(), s.Last()
	n.mu.Unlock()
	over := func() bool {
		if t != nil {
			return n.term != t
		}
		return n.mode != modeRecovering || n.target == nil || s.Last() != last
	}
	for {
		rctx, cancel := context.WithTimeout(ctx, n.cfg.RequestTimeout)
		q := *req // one that was given up may still be read
		q.Prev = prev
		if t == nil {
			q.Best = best
		}
		r, err := n.cfg.Transport.Fetch(rctx, peer, &q)
		cancel()
		if err != nil {
			return err
		}
		if t != nil && r.Promised != t.epoch {
			return errBehind
		}
		if r.NeedSnapshot {
			if err := n.takeSnapshot(ctx, peer); err != nil {
				return err
			}
			n.mu.Lock()
			prev, last = s.Base(), s.Last()
			if e, ok := s.EpochAt(n.applied.Load()); ok {
				prev = Position{Epoch: e, Index: n.applied.Load()}
			}
			n.mu.Unlock()
			continue
		}
		n.mu.Lock()
		if over() {
			n.mu.Unlock()
			return errBehind
		}
		if !r.OK {
			i := max(min(r.Hint, prev.Index-1), s.Base().Index)
			e, ok := s.EpochAt(i)
			if !ok || i == prev.Index {
				n.mu.Unlock()
				return fmt.Errorf("no common entry at or before %v", prev)
			}
			prev = Position{Epoch: e, Index: i}
			n.mu.Unlock()
			continue
		}
		if len(r.Entries) > 0 {
			// A log that goes on past best can be of a later epoch.
			if err := n.promiseLocked(r.Entries[len(r.Entries)-1].Epoch); err != nil {
				n.mu.Unlock()
				return err
			}
			if _, ok, err := n.appendLocked(prev, r.Entries); err != nil || !ok {
				n.mu.Unlock()
				return fmt.Errorf("entries after %v don't fit: %w", prev, err)
			}
			prev = r.Entries[len(r.Entries)-1].pos()
		}
		last = s.Last()
		done := last == best || t == nil && !prev.Less(best)
		n.mu.Unlock()
		if done {
			return nil
		}
		if len(r.Entries) == 0 {
			return fmt.Errorf("the log ended at %v before %v", prev, best)
		}
	}
}

// noticeWait is how long the news that entries are committed waits for another
// entry to go with. Nobody waits for it, and an entry that came just after it was
// sent would have to wait for its answer.
const noticeWait = 3 * time.Millisecond

// replicate sends the log to one master for as long as t lasts.
func (n *Node) replicate(t *term, peer *peer) {
	s := n.cfg.Storage
	next := t.start
	told, waited := uint64(0), false // what it knows is committed
	for t.ctx.Err() == nil {
		n.mu.Lock()
		if n.term != t || n.leaves(t, peer) {
			n.mu.Unlock()
			return
		}
		to := n.at(peer.Member)
		req := &AppendReq{Head: n.head(t.epoch).to(to), Learner: peer.learner}
		last, base := s.Last(), s.Base()
		next = max(min(next, last.Index+1), 1)
		req.Commit = n.commit
		if next > last.Index && req.Commit > told && !waited {
			n.mu.Unlock()
			if waited = true; !n.pause(t, peer, noticeWait) {
				return
			}
			continue
		}
		waited = false
		if next <= base.Index {
			req.NeedSnapshot, req.Prev = true, base
		} else {
			e, ok := s.EpochAt(next - 1)
			if !ok {
				n.failLocked(fmt.Errorf("entry %d is missing from the log", next-1))
				n.mu.Unlock()
				return
			}
			req.Prev = Position{Epoch: e, Index: next - 1}
		}
		n.mu.Unlock()

		if !req.NeedSnapshot && next <= last.Index {
			entries, err := s.Read(next, n.cfg.BatchBytes)
			if err != nil || len(entries) == 0 || entries[0].Index != next {
				// Compacted meanwhile, or this term is over.
				if !n.pause(t, peer, n.cfg.Heartbeat/10) {
					return
				}
				continue
			}
			req.Entries = entries
		}

		ctx, cancel := context.WithTimeout(t.ctx, n.cfg.RequestTimeout)
		r, err := n.cfg.Transport.Append(ctx, to, req)
		cancel()
		if err != nil {
			if !n.sleepTerm(t, n.cfg.Heartbeat) {
				return
			}
			continue
		}
		if r.Promised > t.epoch {
			n.sawEpoch(r.Promised)
			n.stepDown(t, to.ID+" has promised a higher epoch")
			return
		}
		n.mu.Lock()
		if n.term != t {
			n.mu.Unlock()
			return
		}
		if r.Votes || !r.OK {
			peer.heard = time.Now()
		}
		if r.OK || r.NoRoom {
			peer.room = r.Room
		}
		if r.NoRoom {
			n.mu.Unlock()
			if !n.sleepTerm(t, n.cfg.Heartbeat) {
				return
			}
			continue
		}
		more := false
		switch {
		case r.OK:
			told = req.Commit
			next = r.Match + 1
			peer.has = r.Match
			if r.Votes && r.Match > peer.match {
				peer.match = r.Match
				n.advanceLocked(t)
			}
			more = next <= s.Last().Index
		case req.NeedSnapshot:
			next = r.Hint
			more = next > base.Index
		default:
			if r.Hint == 0 {
				next = max(next-1, 1)
			} else {
				next = r.Hint
			}
			more = true
		}
		n.mu.Unlock()
		if !more && !n.pause(t, peer, n.cfg.Heartbeat) {
			return
		}
	}
}

// pause waits for d or for there to be something to send.
func (n *Node) pause(t *term, peer *peer, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-peer.kick:
	case <-t.ctx.Done():
		return false
	}
	return true
}

func (n *Node) sleepTerm(t *term, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-t.ctx.Done():
		return false
	}
}

// advanceLocked commits what a majority has, if it ends in an entry of this
// epoch. One of an earlier epoch can be on a majority and still be replaced.
func (n *Node) advanceLocked(t *term) {
	for {
		last := n.cfg.Storage.Last().Index
		has := []uint64{last}
		for _, p := range t.peers {
			has = append(has, p.match)
		}
		slices.Sort(has)
		index := uint64(0)
		for _, i := range slices.Backward(has) {
			if n.known().quorum(func(num uint32) bool {
				p := t.peers[num]
				return num == n.hs.Number || p != nil && p.match >= i
			}) {
				index = i
				break
			}
		}
		if index <= n.commit {
			return
		}
		if e, ok := n.cfg.Storage.EpochAt(index); !ok || e != t.epoch {
			return
		}
		sets := len(n.known())
		n.commitLocked(index)
		if n.term != t {
			return
		}
		t.kickAll() // tell the others it is committed
		if len(n.known()) == sets {
			return
		}
		n.meet(t)
		// Only the new masters count from now on.
	}
}

func (t *term) kickAll() {
	for _, p := range t.peers {
		select {
		case p.kick <- struct{}{}:
		default:
		}
	}
}

// propose writes requests to the log in batches.
func (n *Node) propose(t *term) {
	for {
		var batch []*waiter
		select {
		case w := <-t.queue:
			batch = append(batch, w)
		case <-t.ctx.Done():
			return
		}
		size := len(batch[0].data)
	more:
		for len(batch) < 512 && size < n.cfg.BatchBytes {
			select {
			case w := <-t.queue:
				batch = append(batch, w)
				size += len(w.data)
			default:
				break more
			}
		}

		n.mu.Lock()
		if n.term != t {
			n.mu.Unlock()
			return
		}
		index := n.cfg.Storage.Last().Index
		entries := make([]Entry, len(batch))
		n.waitMu.Lock()
		for i, w := range batch {
			index++
			entries[i] = Entry{Index: index, Epoch: t.epoch, Data: w.data}
			w.epoch = t.epoch
			n.waiters[index] = w
		}
		n.waitMu.Unlock()
		if err := n.cfg.Storage.Append(entries); err != nil {
			if errors.Is(err, ErrNoRoom) { // surely not done, so another master may be asked
				n.waitMu.Lock()
				for i, w := range batch {
					delete(n.waiters, entries[i].Index)
					w.err = ErrNotActive
					close(w.done)
				}
				n.waitMu.Unlock()
			}
			n.failLocked(err)
			n.mu.Unlock()
			return
		}
		t.kickAll()
		n.advanceLocked(t)
		n.mu.Unlock()
		select {
		case n.aheadCh <- struct{}{}:
		default:
		}
	}
}

// change proposes another set of masters. mu is held.
func (n *Node) change(t *term, members []Member, next uint32) (*waiter, error) {
	k := n.known()
	if n.commit < t.start {
		// Raft's rule: what earlier epochs left has to be settled first.
		return nil, fmt.Errorf("%w: this master has only just become active", ErrLater)
	}
	if len(k) > 1 {
		return nil, fmt.Errorf("%w: another change of the masters isn't done", ErrLater)
	}
	s := k.newest()
	s.Members, s.Next = members, next
	e := Entry{Index: n.cfg.Storage.Last().Index + 1, Epoch: t.epoch, Set: true, Data: s.encode()}
	w := &waiter{epoch: t.epoch, done: make(chan struct{})}
	n.waitMu.Lock()
	n.waiters[e.Index] = w
	n.waitMu.Unlock()
	if err := n.write([]Entry{e}); err != nil {
		return nil, err
	}
	n.meet(t)
	t.kickAll()
	n.advanceLocked(t)
	return w, nil
}

func (n *Node) wait(ctx context.Context, w *waiter) error {
	select {
	case <-w.done:
		return w.err
	case <-ctx.Done():
		return ErrUnknown
	}
}

// slack is how many entries a master may be behind when it is added. Until it
// has them, writes may have to wait for it.
const slack = 1000

// AddMaster has another master catch up and then adds it, or gives one that
// there is another address. It returns ctx's error while that one is still
// behind, and by how many entries; asked again it goes on from there.
func (n *Node) AddMaster(ctx context.Context, id, addr string) (behind uint64, err error) {
	n.mu.Lock()
	t := n.term
	if n.mode != modeActive {
		n.mu.Unlock()
		return 0, ErrNotActive
	}
	k := n.known()
	n.mu.Unlock()
	cur := k.newest()
	old, there := cur.named(id)
	if !there {
		// If it is being removed that may take its vote, until a majority knows
		// that it is done. With another number it wouldn't have that any more.
		if err := n.settled(ctx, t); err != nil {
			return 0, err
		}
	}
	if there && old.Addr == addr {
		return 0, n.settled(ctx, t)
	}
	for _, m := range cur.Members {
		if m.Addr == addr {
			return 0, fmt.Errorf("%s is the address of master %s", addr, m.ID)
		}
	}
	actx, cancel := context.WithTimeout(ctx, n.cfg.RequestTimeout)
	r, err := n.cfg.Transport.Ask(actx, Member{ID: id, Addr: addr}, n.askReq(false))
	cancel()
	switch {
	case err != nil:
		return 0, fmt.Errorf("no answer from a master at %s: %w", addr, err)
	case r.ID != id:
		return 0, fmt.Errorf("the master at %s is called %q, not %q", addr, r.ID, id)
	case len(r.Sets) > 0 && !r.Sets[0].Set.sameCluster(cur.Cluster, cur.Founders):
		return 0, fmt.Errorf("%s is a master of another cluster. If nothing there is needed, stop it, delete its master folder, and start it with this cluster's masters in its configuration", id)
	case there && (!r.Numbered || r.Number != old.Number):
		return 0, fmt.Errorf("the master at %s isn't the %s that is known: remove that one first", addr, id)
	}

	n.mu.Lock()
	if n.term != t {
		n.mu.Unlock()
		return 0, ErrNotActive
	}
	n.seen = max(n.seen, r.Self.Promised)
	if there {
		n.mu.Unlock()
		l := slices.Clone(cur.Members)
		l[slices.Index(l, old)].Addr = addr
		return 0, n.changeTo(ctx, t, cur, l, cur.Next)
	}
	var p *peer
	for _, x := range t.peers {
		if x.learner != 0 && x.ID == id {
			if p = x; x.learner != r.Disk || x.Addr != addr {
				x.wanted, p = time.Time{}, nil // its data was deleted meanwhile
			}
		}
	}
	if now := n.known(); p == nil && (len(now) > 1 || now[0].At != k[len(k)-1].At) {
		n.mu.Unlock()
		return 0, fmt.Errorf("%w: the masters were changed meanwhile", ErrLater)
	}
	if p == nil {
		num := cur.Next
		if r.Numbered {
			num = max(num, r.Number+1)
		}
		for t.peers[num] != nil {
			num++
		}
		if num > maxNumber {
			n.mu.Unlock()
			return 0, errors.New("no number is left for another master")
		}
		p = &peer{Member: Member{num, id, addr}, learner: r.Disk, kick: make(chan struct{}, 1), wanted: time.Now()}
		t.peers[num] = p
		n.spawn(func() { n.replicate(t, p) })
	}
	for {
		p.wanted = time.Now()
		if n.term != t {
			n.mu.Unlock()
			return 0, ErrNotActive
		}
		last := n.cfg.Storage.Last().Index
		if behind = last - min(p.has, last); p.has > 0 && behind <= slack {
			break
		}
		n.mu.Unlock()
		select {
		case <-time.After(n.cfg.Heartbeat / 4):
		case <-ctx.Done():
			return behind, ctx.Err()
		}
		n.mu.Lock()
	}
	cur = n.known().newest()
	n.mu.Unlock()
	if _, ok := cur.named(id); ok {
		return 0, n.settled(ctx, t) // somebody else asked for the same
	}
	return 0, n.changeTo(ctx, t, cur, append(slices.Clone(cur.Members), p.Member), max(cur.Next, p.Number+1))
}

// changeTo changes the masters from what they were when that was decided, and
// waits until it is committed.
func (n *Node) changeTo(ctx context.Context, t *term, from Set, members []Member, next uint32) error {
	if err := n.canChange(ctx, t, from.Members, members); err != nil {
		return err
	}
	n.mu.Lock()
	if n.mode != modeActive || n.term != t {
		n.mu.Unlock()
		return ErrNotActive
	}
	if !slices.Equal(n.known().newest().Members, from.Members) {
		n.mu.Unlock()
		return fmt.Errorf("%w: the masters were changed meanwhile", ErrLater)
	}
	w, err := n.change(t, members, next)
	n.mu.Unlock()
	if err != nil {
		return err
	}
	if err := n.wait(ctx, w); err != nil {
		return err
	}
	return n.settled(ctx, t)
}

// settled waits until no change of the masters is under way, and a majority
// knows it. If only this one did and lost its disk, the others would go on
// asking a master that was removed, and that may be gone.
func (n *Node) settled(ctx context.Context, t *term) error {
	for {
		n.mu.Lock()
		over, done := n.term != t, len(n.known()) == 1
		n.mu.Unlock()
		switch {
		case over:
			return ErrNotActive
		case done:
			// Whoever has an entry made after the change was told with it that the
			// change is committed.
			_, err := n.submit(ctx, nil)
			return err
		}
		select {
		case <-time.After(n.cfg.Heartbeat / 4):
		case <-ctx.Done():
			return ErrUnknown
		}
	}
}

// RemoveMaster takes a master out of the cluster, whether it answers or not.
func (n *Node) RemoveMaster(ctx context.Context, id string) error {
	n.mu.Lock()
	t := n.term
	if n.mode != modeActive {
		n.mu.Unlock()
		return ErrNotActive
	}
	k := n.known().newest()
	m, ok := k.named(id)
	self := ok && n.in(Set{Members: []Member{m}})
	n.mu.Unlock()
	if !ok {
		return n.settled(ctx, t)
	}
	if len(k.Members) == 1 {
		return fmt.Errorf("%s is the only master", id)
	}
	if self {
		return ErrSelf
	}
	return n.changeTo(ctx, t, k, slices.DeleteFunc(slices.Clone(k.Members), func(x Member) bool { return x == m }), k.Next)
}

// canChange asks whether majorities of the masters before and after a change
// are there to vote, or caught up in the case of the new one. Without them the
// change would stop everything, and couldn't be undone. What they said a moment
// ago isn't enough: one may have lost its disk since.
func (n *Node) canChange(ctx context.Context, t *term, before, after []Member) error {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.RequestTimeout)
	defer cancel()
	sets := Sets{{Set: Set{Members: before}}, {Set: Set{Members: after}}}
	n.mu.Lock()
	head, ask := n.head(t.epoch), n.others(sets)
	n.mu.Unlock()
	there := make(chan uint32, len(ask))
	for _, m := range ask {
		n.spawn(func() {
			r, err := n.cfg.Transport.Confirm(ctx, m, &ConfirmReq{head.to(m)})
			if _, votes := sets[0].Set.number(m.Number); err != nil || votes && !r.OK {
				there <- head.From.Number
				return
			}
			there <- m.Number
		})
	}
	ok := map[uint32]bool{head.From.Number: true}
	for i := 0; ; i++ {
		if sets.quorum(func(num uint32) bool { return ok[num] }) {
			return nil
		}
		if i == len(ask) {
			break
		}
		select {
		case num := <-there:
			ok[num] = true
		case <-ctx.Done():
			i = len(ask) - 1
		}
	}
	return errors.New("too few masters answer: it takes a majority of those there are, and of those there will be")
}

// Propose adds a change to the log and returns what applying it returned, once
// a majority has it. After ErrUnknown it may still take effect.
func (n *Node) Propose(ctx context.Context, data []byte) (any, error) {
	if len(data) == 0 {
		return nil, errors.New("empty change")
	}
	return n.submit(ctx, data)
}

// submit has an entry made, without data for one that changes nothing.
func (n *Node) submit(ctx context.Context, data []byte) (any, error) {
	n.mu.Lock()
	t, active := n.term, n.mode == modeActive
	n.mu.Unlock()
	if !active {
		return nil, ErrNotActive
	}
	w := &waiter{data: data, done: make(chan struct{})}
	select {
	case t.queue <- w:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.ctx.Done():
		return nil, ErrNotActive
	}
	select {
	case <-w.done:
		return w.res, w.err
	case <-ctx.Done():
	case <-t.ctx.Done():
		select {
		case <-w.done:
			return w.res, w.err
		default:
		}
	}
	return nil, ErrUnknown
}

// ReadBarrier returns once the state here has every change acknowledged by any
// master before the call. It fails when that can't be established.
func (n *Node) ReadBarrier(ctx context.Context) error {
	n.mu.Lock()
	t, active, commit := n.term, n.mode == modeActive, n.commit
	n.mu.Unlock()
	if !active {
		return ErrNotActive
	}
	if err := n.confirm(ctx, t); err != nil {
		return err
	}
	return n.waitApplied(ctx, t, commit)
}

// confirm joins a round of asking the others that has not started yet, so its
// answers are from after the call.
func (n *Node) confirm(ctx context.Context, t *term) error {
	n.mu.Lock()
	alone := n.known().quorum(func(num uint32) bool { return num == n.hs.Number })
	n.mu.Unlock()
	if alone {
		return nil
	}
	t.confirmMu.Lock()
	if t.confirmNext == nil {
		t.confirmNext = &confirmRound{done: make(chan struct{})}
	}
	r := t.confirmNext
	if !t.confirming {
		if t.confirming = n.spawn(func() { n.confirmLoop(t) }); !t.confirming {
			t.confirmMu.Unlock()
			return ErrNotActive
		}
	}
	t.confirmMu.Unlock()
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
		return ctx.Err()
	case <-t.ctx.Done():
		return ErrNotActive
	}
}

func (n *Node) confirmLoop(t *term) {
	for {
		t.confirmMu.Lock()
		r := t.confirmNext
		t.confirmNext = nil
		if r == nil {
			t.confirming = false
			t.confirmMu.Unlock()
			return
		}
		t.confirmMu.Unlock()
		r.err = n.confirmOnce(t)
		close(r.done)
	}
}

func (n *Node) confirmOnce(t *term) error {
	ctx, cancel := context.WithTimeout(t.ctx, n.cfg.RequestTimeout)
	defer cancel()
	n.mu.Lock()
	head, sets := n.head(t.epoch), n.known()
	peers := n.others(sets)
	n.mu.Unlock()
	type answer struct {
		number uint32
		*ConfirmResp
	}
	answers := make(chan answer, len(peers))
	for _, p := range peers {
		n.spawn(func() {
			r, err := n.cfg.Transport.Confirm(ctx, p, &ConfirmReq{head.to(p)})
			if err != nil {
				r = nil
			}
			answers <- answer{p.Number, r}
		})
	}
	ok := map[uint32]bool{head.From.Number: true}
	if sets.quorum(func(num uint32) bool { return ok[num] }) {
		return nil
	}
	for range peers {
		var r answer
		select {
		case r = <-answers:
		case <-ctx.Done():
			return ErrNotActive
		}
		if r.ConfirmResp == nil {
			continue
		}
		if r.Promised > t.epoch {
			n.sawEpoch(r.Promised)
			n.stepDown(t, "a higher epoch was promised")
			return ErrNotActive
		}
		if r.OK {
			if ok[r.number] = true; sets.quorum(func(num uint32) bool { return ok[num] }) {
				return nil
			}
		}
	}
	return ErrNotActive
}

func (n *Node) waitApplied(ctx context.Context, t *term, index uint64) error {
	for {
		n.waitMu.Lock()
		bus := n.applyBus
		n.waitMu.Unlock()
		if n.applied.Load() >= index {
			return nil
		}
		select {
		case <-bus:
		case <-ctx.Done():
			return ctx.Err()
		case <-t.ctx.Done():
			return ErrNotActive
		}
	}
}
