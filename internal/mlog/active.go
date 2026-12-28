package mlog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// epochSlots is how many masters can be told apart by their epochs.
const epochSlots = 64

// nextEpoch returns this master's lowest epoch above e. No other master ever
// uses it.
func (n *Node) nextEpoch(e uint64) uint64 {
	return (e/epochSlots+1)*epochSlots + uint64(n.position)
}

// Activate makes this master the active one, if a majority lets it. It returns
// once every acknowledged change is in its log and committed under its epoch.
func (n *Node) Activate(ctx context.Context) error {
	n.mu.Lock()
	if !n.votes() {
		defer n.mu.Unlock()
		return fmt.Errorf("master %s isn't ready: %s", n.cfg.ID, n.mode)
	}
	if n.term != nil {
		defer n.mu.Unlock()
		if n.mode == modeActive {
			return nil
		}
		return errors.New("already taking over")
	}
	epoch := n.nextEpoch(max(n.promised.Load(), n.seen))
	if err := n.promiseLocked(epoch); err != nil {
		n.mu.Unlock()
		return err
	}
	t := &term{epoch: epoch, match: map[string]uint64{}, heard: map[string]time.Time{},
		kick: map[string]chan struct{}{}, queue: make(chan *waiter, 1024)}
	t.ctx, t.cancel = context.WithCancel(n.ctx)
	for _, p := range n.peers {
		t.kick[p] = make(chan struct{}, 1)
		t.heard[p] = time.Now()
	}
	n.term, n.mode, n.leader = t, modeTaking, n.cfg.ID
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
		peer string
		resp *PrepareResp
	}
	pctx, cancel := context.WithTimeout(ctx, n.cfg.RequestTimeout)
	defer cancel()
	answers := make(chan promise, len(n.peers))
	has := n.cfg.Storage.Last()
	for _, p := range n.peers {
		if !n.spawn(func() {
			r, err := n.cfg.Transport.Prepare(pctx, p, &PrepareReq{From: n.cfg.ID, Epoch: t.epoch, Last: has})
			if err != nil {
				r = nil
			}
			answers <- promise{p, r}
		}) {
			return ErrStopped
		}
	}
	var promised []promise
	for got := 0; len(promised) < n.majority-1; got++ {
		if got == len(n.peers) {
			return errors.New("no majority promised")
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
				promised = append(promised, a)
			}
		case <-pctx.Done():
			return errors.New("no majority promised in time")
		case <-t.ctx.Done():
			return errBehind
		}
	}

	// 2. Those promises still stand, all of them at once. One given by a master
	// that has since lost its disk doesn't: it no longer knows of it.
	for _, p := range promised {
		r, err := n.cfg.Transport.Confirm(pctx, p.peer, &ConfirmReq{From: n.cfg.ID, Epoch: t.epoch})
		if err != nil {
			return fmt.Errorf("confirming %s's promise: %w", p.peer, err)
		}
		if !r.OK || r.Promised != t.epoch {
			return errBehind
		}
	}

	// 3. Take the newest log among them.
	n.mu.Lock()
	best, from := n.cfg.Storage.Last(), ""
	n.mu.Unlock()
	for _, p := range promised {
		if best.Less(p.resp.Last) {
			best, from = p.resp.Last, p.peer
		}
	}
	if from != "" {
		if err := n.copyLog(ctx, t, from, best); err != nil {
			return fmt.Errorf("copying the log from %s: %w", from, err)
		}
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
	if err := n.cfg.Storage.Append([]Entry{{Index: last.Index + 1, Epoch: t.epoch}}); err != nil {
		err = n.failLocked(err)
		n.mu.Unlock()
		return err
	}
	t.start = last.Index + 1
	for _, p := range n.peers {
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
	n.log.Info("active", "epoch", t.epoch, "at", n.cfg.Storage.Last(), "copied_from", from)
	return nil
}

func (n *Node) sawEpoch(e uint64) {
	n.mu.Lock()
	n.seen = max(n.seen, e)
	n.mu.Unlock()
}

// copyLog makes this log equal to peer's, which ends at best and can't change
// while its promise of this epoch stands.
func (n *Node) copyLog(ctx context.Context, t *term, peer string, best Position) error {
	s := n.cfg.Storage
	n.mu.Lock()
	prev := s.Last()
	n.mu.Unlock()
	for {
		rctx, cancel := context.WithTimeout(ctx, n.cfg.RequestTimeout)
		r, err := n.cfg.Transport.Fetch(rctx, peer, &FetchReq{From: n.cfg.ID, Epoch: t.epoch, Prev: prev})
		cancel()
		if err != nil {
			return err
		}
		if r.Promised != t.epoch {
			return errBehind
		}
		if r.NeedSnapshot {
			if err := n.takeSnapshot(ctx, peer); err != nil {
				return err
			}
			n.mu.Lock()
			prev = s.Base()
			if e, ok := s.EpochAt(n.applied.Load()); ok {
				prev = Position{Epoch: e, Index: n.applied.Load()}
			}
			n.mu.Unlock()
			continue
		}
		n.mu.Lock()
		if n.term != t {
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
			if _, ok, err := n.appendLocked(prev, r.Entries); err != nil || !ok {
				n.mu.Unlock()
				return fmt.Errorf("entries after %v don't fit: %w", prev, err)
			}
			prev = r.Entries[len(r.Entries)-1].pos()
		}
		done := s.Last() == best
		n.mu.Unlock()
		if done {
			return nil
		}
		if len(r.Entries) == 0 {
			return fmt.Errorf("the log ended at %v before %v", prev, best)
		}
	}
}

// replicate sends the log to one master for as long as t lasts.
func (n *Node) replicate(t *term, peer string) {
	s := n.cfg.Storage
	next := t.start
	for t.ctx.Err() == nil {
		req := &AppendReq{From: n.cfg.ID, Epoch: t.epoch}
		n.mu.Lock()
		if n.term != t {
			n.mu.Unlock()
			return
		}
		last, base := s.Last(), s.Base()
		next = max(min(next, last.Index+1), 1)
		req.Commit = n.commit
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
		r, err := n.cfg.Transport.Append(ctx, peer, req)
		cancel()
		if err != nil {
			if !n.sleepTerm(t, n.cfg.Heartbeat) {
				return
			}
			continue
		}
		if r.Promised > t.epoch {
			n.sawEpoch(r.Promised)
			n.stepDown(t, peer+" has promised a higher epoch")
			return
		}
		n.mu.Lock()
		if n.term != t {
			n.mu.Unlock()
			return
		}
		if r.Votes || !r.OK {
			t.heard[peer] = time.Now()
		}
		more := false
		switch {
		case r.OK:
			next = r.Match + 1
			if r.Votes && r.Match > t.match[peer] {
				t.match[peer] = r.Match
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
func (n *Node) pause(t *term, peer string, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.kick[peer]:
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
	has := []uint64{n.cfg.Storage.Last().Index}
	for _, p := range n.peers {
		has = append(has, t.match[p])
	}
	slices.Sort(has)
	index := has[len(has)-n.majority]
	if index <= n.commit {
		return
	}
	if e, ok := n.cfg.Storage.EpochAt(index); !ok || e != t.epoch {
		return
	}
	n.commitLocked(index)
	for _, k := range t.kick {
		select {
		case k <- struct{}{}: // tell the others it is committed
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
			n.failLocked(err)
			n.mu.Unlock()
			return
		}
		for _, k := range t.kick {
			select {
			case k <- struct{}{}:
			default:
			}
		}
		n.advanceLocked(t)
		n.mu.Unlock()
	}
}

// Propose adds a change to the log and returns what applying it returned, once
// a majority has it. After ErrUnknown it may still take effect.
func (n *Node) Propose(ctx context.Context, data []byte) (any, error) {
	if len(data) == 0 {
		return nil, errors.New("empty change")
	}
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
	if len(n.peers) == 0 {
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
	answers := make(chan *ConfirmResp, len(n.peers))
	for _, p := range n.peers {
		n.spawn(func() {
			r, err := n.cfg.Transport.Confirm(ctx, p, &ConfirmReq{From: n.cfg.ID, Epoch: t.epoch})
			if err != nil {
				r = nil
			}
			answers <- r
		})
	}
	ok := 1
	for range n.peers {
		var r *ConfirmResp
		select {
		case r = <-answers:
		case <-ctx.Done():
			return ErrNotActive
		}
		if r == nil {
			continue
		}
		if r.Promised > t.epoch {
			n.sawEpoch(r.Promised)
			n.stepDown(t, "a higher epoch was promised")
			return ErrNotActive
		}
		if r.OK {
			if ok++; ok >= n.majority {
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
