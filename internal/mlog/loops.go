package mlog

import (
	"context"
	"fmt"
	"time"
)

// applyLoop applies committed entries, in order, on every master.
func (n *Node) applyLoop() {
	for {
		select {
		case <-n.applyCh:
		case <-n.ctx.Done():
			return
		}
		for n.ctx.Err() == nil {
			more, err := n.applySome()
			if err != nil {
				n.mu.Lock()
				n.failLocked(err)
				n.mu.Unlock()
				return
			}
			if !more {
				break
			}
		}
	}
}

func (n *Node) applySome() (more bool, err error) {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	from := n.applied.Load() + 1
	n.mu.Lock()
	commit := n.commit
	n.mu.Unlock()
	if from > commit {
		return false, nil
	}
	// Committed entries don't change, so they can be read without mu.
	entries, err := n.cfg.Storage.Read(from, n.cfg.BatchBytes)
	if err != nil {
		return false, err
	}
	if len(entries) == 0 || entries[0].Index != from {
		return false, fmt.Errorf("committed entry %d is missing", from)
	}
	for i, e := range entries {
		if e.Index > commit {
			entries = entries[:i]
			break
		}
	}
	results, err := n.cfg.State.Apply(entries)
	if err != nil {
		return false, fmt.Errorf("applying entry %d: %w", from, err)
	}
	last := entries[len(entries)-1].Index
	n.appliedTo(last)

	n.waitMu.Lock()
	for i, e := range entries {
		w := n.waiters[e.Index]
		if w == nil {
			continue
		}
		delete(n.waiters, e.Index)
		if w.epoch == e.Epoch {
			w.res = results[i]
		} else {
			w.err = ErrUnknown
		}
		close(w.done)
	}
	n.waitMu.Unlock()

	n.mu.Lock()
	base := n.cfg.Storage.Base()
	n.mu.Unlock()
	if last > base.Index+2*n.cfg.KeepEntries {
		if err := n.cfg.State.Sync(); err != nil {
			return false, err
		}
		n.mu.Lock()
		err := n.cfg.Storage.Compact(last - n.cfg.KeepEntries)
		n.mu.Unlock()
		if err != nil {
			return false, err
		}
	}
	return last < commit, nil
}

func (n *Node) appliedTo(index uint64) {
	n.applied.Store(index)
	n.waitMu.Lock()
	close(n.applyBus)
	n.applyBus = make(chan struct{})
	n.waitMu.Unlock()
}

// pullSnapshotLocked starts copying peer's state, unless that is going on.
func (n *Node) pullSnapshotLocked(peer string) {
	if n.pulling {
		return
	}
	n.pulling = true
	n.spawn(func() {
		if err := n.takeSnapshot(n.ctx, peer); err != nil {
			n.log.Warn("copying the state failed", "from", peer, "error", err)
		}
		n.mu.Lock()
		n.pulling = false
		n.mu.Unlock()
	})
}

// takeSnapshot replaces the state with peer's, which holds only committed
// changes, so it is right whoever is active.
func (n *Node) takeSnapshot(ctx context.Context, peer string) error {
	r, err := n.cfg.Transport.Snapshot(ctx, peer)
	if err != nil {
		return err
	}
	defer r.Close()
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	if err := n.cfg.State.Restore(r); err != nil {
		return err
	}
	at := n.cfg.State.Applied()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.failed != nil {
		return n.failed
	}
	if at.Index < n.applied.Load() {
		return n.failLocked(fmt.Errorf("a snapshot moved the state back from %d to %v", n.applied.Load(), at))
	}
	if e, ok := n.cfg.Storage.EpochAt(at.Index); !ok || e != at.Epoch {
		if err := n.cfg.Storage.Reset(at); err != nil {
			return n.failLocked(err)
		}
	}
	n.commit = max(n.commit, at.Index)
	n.appliedTo(at.Index)
	n.log.Info("took a copy of the state", "from", peer, "at", at)
	return nil
}

// askAll asks every other master what it knows, and returns the answers.
func (n *Node) askAll(tell bool) map[string]*AskResp {
	n.mu.Lock()
	req := &AskReq{From: n.cfg.ID, Tell: tell, Self: Witness{Promised: n.promised.Load(), Last: n.cfg.Storage.Flushed()}}
	n.mu.Unlock()
	type answer struct {
		peer string
		r    *AskResp
	}
	ch := make(chan answer, len(n.peers))
	ctx, cancel := n.call()
	defer cancel()
	for _, p := range n.peers {
		go func() {
			r, err := n.cfg.Transport.Ask(ctx, p, req)
			if err != nil {
				r = nil
			}
			ch <- answer{p, r}
		}()
	}
	out := map[string]*AskResp{}
	for range n.peers {
		if a := <-ch; a.r != nil {
			out[a.peer] = a.r
			n.sawEpoch(a.r.Self.Promised)
		}
	}
	return out
}

// witnessLoop has the others remember what this master has.
func (n *Node) witnessLoop() {
	for n.sleep(n.cfg.WitnessEvery) {
		if n.Ready() {
			n.askAll(true)
		}
	}
}

// joinLoop finds out, once, whether this master's data can be relied on.
func (n *Node) joinLoop() {
	wait := 20 * time.Millisecond
	for {
		answers := n.askAll(false)
		n.mu.Lock()
		done, err := n.joinLocked(answers)
		n.mu.Unlock()
		if err != nil {
			n.log.Error("starting failed", "error", err)
			return
		}
		if done {
			return
		}
		if !n.sleep(wait) {
			return
		}
		wait = min(wait*2, time.Second)
	}
}

func (n *Node) joinLocked(answers map[string]*AskResp) (done bool, err error) {
	if n.failed != nil {
		return true, n.failed
	}
	last, promised := n.cfg.Storage.Last(), n.promised.Load()
	if n.mode == modeStarting {
		counted := 0
		for peer, a := range answers {
			if a.Recovering && !a.Tail {
				continue
			}
			counted++
			if a.Known && (promised < a.You.Promised || last.Less(a.You.Last)) && !n.cfg.TrustData {
				n.log.Warn("this master's data is older than what it had before", "witness", peer,
					"has", last, "had", a.You.Last, "promised", promised, "had_promised", a.You.Promised)
				if err := n.cfg.Storage.SaveHard(HardState{Promised: promised, Recovering: true}); err != nil {
					return true, n.failLocked(err)
				}
				n.mode = modeRecovering
				return false, nil
			}
		}
		if counted < n.majority-1 {
			return false, nil
		}
		n.mode = modeFollowing
		n.log.Info("ready", "at", last, "promised", promised)
		return true, nil
	}

	// Recovering. Every other master has to answer. A master saves an entry, or
	// its own promise, before it asks anybody to acknowledge it, so whatever
	// this one acknowledged and forgot is known to the one that asked. Fewer
	// answers could leave that one out.
	//
	// If the one that asked has forgotten too, what a majority acknowledged is
	// still on another, as long as no more masters have forgotten than may fail.
	// That other one may have answered here before it acknowledged, so the
	// answers used are from a round begun after the forgetful ones were known.
	//
	// Masters that lost only the end of their logs, to a power cut, don't count
	// against that limit: with all of them answering, whatever is left on any is
	// found. If more were cut off at once than may fail, that is all there is.
	if n.target != nil {
		return n.mode != modeRecovering, nil
	}
	if len(answers) < len(n.peers) {
		n.forgot = nil
		return false, nil
	}
	history, ok := n.agree(answers)
	if !ok {
		n.forgot = nil
		return false, nil
	}
	forgot, wiped := map[string]bool{}, 0
	if !n.tail {
		wiped++
	}
	empty, usable, settled := last == Position{}, true, n.forgot != nil
	target := Position{}
	founder, others := false, last != Position{}
	for peer, a := range answers {
		if a.Founded {
			founder = true
		} else if a.Self.Last != (Position{}) {
			others = true
		}
		promised = max(promised, a.Self.Promised)
		if a.Known {
			promised = max(promised, a.You.Promised)
		}
		if target.Less(a.Self.Last) {
			target = a.Self.Last
		}
		empty = empty && a.Self.Last == Position{}
		switch {
		case a.Recovering:
			forgot[peer] = true
			settled = settled && n.forgot[peer]
			if !a.Tail {
				wiped++
			}
		case !a.Ready:
			usable = false
		}
	}
	usable = usable && wiped <= len(n.cfg.Members)-n.majority
	n.forgot = forgot
	switch {
	case !settled:
	case empty && history == "":
		// Nothing was ever written: a new cluster.
		if err := n.adopt(history); err != nil {
			return true, err
		}
		if err := n.save(HardState{Promised: promised}); err != nil {
			return true, err
		}
		n.mode, n.fresh, n.tail = modeFollowing, false, false
		n.log.Info("ready, in a new cluster")
		return true, nil
	case founder && !others:
		// The first master of a history has only what it began with, and the
		// rest have nothing. So nobody has acknowledged anything in it, and this
		// one only lacks that beginning. It can't be active without.
		if err := n.adopt(history); err != nil {
			return true, err
		}
		if err := n.save(HardState{Promised: promised, Recovering: true, Tail: true}); err != nil {
			return true, err
		}
		n.tail, n.target = true, &target
		n.log.Info("joining a rescued cluster", "from", target)
		return true, nil
	case usable:
		if err := n.adopt(history); err != nil {
			return true, err
		}
		if err := n.save(HardState{Promised: promised, Recovering: true, Tail: n.tail}); err != nil {
			return true, err
		}
		if n.tail && !last.Less(target) {
			return true, n.recovered() // nobody has anything newer
		}
		n.target = &target
		n.log.Info("recovering", "from", last, "to", target, "promised", promised)
		return true, nil
	}
	return false, nil
}
