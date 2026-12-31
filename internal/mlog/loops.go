package mlog

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// aheadPause is how many times workAhead does nothing after it was in vain.
const aheadPause = 16

// applyLoop applies committed entries, in order, on every master.
func (n *Node) applyLoop() {
	for {
		select {
		case <-n.applyCh:
		case <-n.aheadCh:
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
		if err := n.workAhead(); err != nil {
			n.log.Warn("working on changes ahead", "error", err)
		}
	}
}

// workAhead has the active master work out what the entries do that the others
// are being sent. That takes about as long as it takes them to answer, and those
// who wait for a change only wait for the longer of the two. Nothing else
// changes: an entry counts when a majority has it, and is applied then.
func (n *Node) workAhead() error {
	s, ok := n.cfg.State.(WorksAhead)
	if !ok {
		return nil
	}
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	if n.unfit {
		return nil
	}
	from := n.applied.Load() + 1
	n.mu.Lock()
	active, commit, last := n.mode == modeActive, n.commit, n.cfg.Storage.Last().Index
	n.mu.Unlock()
	if !active || commit >= from || last < from || n.ahead >= from {
		return nil
	}
	if n.noAhead > 0 {
		n.noAhead--
		return nil
	}
	// These may be replaced while they are read, or have been. Apply sees that.
	entries, err := n.cfg.Storage.Read(from, n.cfg.BatchBytes)
	if err != nil || len(entries) == 0 || entries[0].Index != from {
		return nil
	}
	if err := s.WorkAhead(entries); err != nil {
		return err
	}
	n.ahead = entries[len(entries)-1].Index
	return nil
}

func (n *Node) applySome() (more bool, err error) {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	if n.unfit {
		return false, nil
	}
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
	if n.ahead >= from {
		if worked := n.ahead - from + 1; worked <= uint64(len(entries)) {
			entries = entries[:worked]
		} else {
			// Only some of them count yet, so it was in vain. That happens when
			// there is much to do, which isn't the time to do things twice.
			n.noAhead = aheadPause
		}
		n.ahead = 0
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
		err := n.cfg.State.Sync()
		if err == nil {
			n.mu.Lock()
			err = n.cfg.Storage.Compact(last - n.cfg.KeepEntries)
			n.mu.Unlock()
		}
		if err != nil && !passing(err) { // the log only stays longer then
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
func (n *Node) pullSnapshotLocked(peer Member) {
	if n.pulling {
		return
	}
	n.pulling = true
	n.spawn(func() {
		if err := n.takeSnapshot(n.ctx, peer); err != nil {
			n.log.Warn("copying the state failed", "from", peer.ID, "error", err)
			if passing(err) {
				n.sleep(10 * time.Second)
			}
		}
		n.mu.Lock()
		n.pulling = false
		n.mu.Unlock()
	})
}

// takeSnapshot replaces the state with peer's, which holds only committed
// changes, so it is right whoever is active.
func (n *Node) takeSnapshot(ctx context.Context, peer Member) error {
	r, err := n.cfg.Transport.Snapshot(ctx, peer)
	if err != nil {
		return err
	}
	defer r.Close()
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	n.ahead = 0
	if err := n.cfg.State.Restore(r); err != nil {
		return err
	}
	n.unfit = true
	for {
		at := n.cfg.State.Applied() // another copy may have come while this waited
		n.mu.Lock()
		err := n.fitLog(at)
		n.mu.Unlock()
		if !passing(err) {
			n.unfit = false
			if err == nil {
				n.log.Info("took a copy of the state", "from", peer.ID, "at", at)
			}
			return err
		}
		// The state is that of the copy already, so there is no way back.
		n.applyMu.Unlock()
		ok := n.sleep(time.Second)
		n.applyMu.Lock()
		if !ok {
			return ErrStopped
		}
	}
}

// fitLog has the log go on from the state, which was replaced by one that ends
// at a position. mu and applyMu are held.
func (n *Node) fitLog(at Position) error {
	if n.failed != nil {
		return n.failed
	}
	// Somebody may have taken over since this one was asked for a promise.
	if err := n.promiseLocked(at.Epoch); err != nil {
		return err
	}
	if at.Index < n.applied.Load() {
		return n.failLocked(fmt.Errorf("a snapshot moved the state back from %d to %v", n.applied.Load(), at))
	}
	if e, ok := n.cfg.Storage.EpochAt(at.Index); !ok || e != at.Epoch {
		if err := n.cfg.Storage.Reset(at); err != nil {
			return n.failLocked(err)
		}
	}
	n.appliedTo(at.Index)
	if err := n.loadSets(); err != nil {
		return n.failLocked(err)
	}
	n.commitLocked(at.Index)
	n.settle()
	return nil
}

// answer is what a master said when asked.
type answer struct {
	from Member // who was asked
	*AskResp
}

func (n *Node) askReq(tell bool) *AskReq {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := &AskReq{From: n.self(), Numbered: n.hs.Numbered, Founders: n.founding.Founders, Tell: tell,
		Self: Witness{Promised: n.promised.Load(), Last: n.cfg.Storage.Flushed()}}
	if k := n.known(); len(k) > 0 {
		r.Cluster, r.Founders = k[0].Set.Cluster, k[0].Set.Founders
	} else if n.joining.Members != nil {
		r.Cluster, r.Founders = n.joining.Cluster, n.joining.Founders // its own list may be another
	}
	return r
}

// askAll asks all the masters there may be what they know, and returns what
// those of this cluster answered.
func (n *Node) askAll(tell bool) (out []answer) {
	req := n.askReq(tell)
	n.mu.Lock()
	mine := n.known()
	ask := n.others(mine)
	add := func(m Member) {
		if m.ID != n.cfg.ID && !slices.ContainsFunc(ask, func(o Member) bool { return o.Addr == m.Addr && o.ID == m.ID }) {
			ask = append(ask, m)
		}
	}
	for _, m := range n.heard {
		add(m)
	}
	clear(n.heard)
	if n.mode < modeFollowing {
		for _, m := range n.cfg.Founders {
			add(m)
		}
	}
	n.mu.Unlock()
	ch := make(chan answer, len(ask))
	ctx, cancel := n.call()
	defer cancel()
	for _, p := range ask {
		go func() {
			r, err := n.cfg.Transport.Ask(ctx, p, req)
			if err != nil {
				r = nil
			}
			ch <- answer{p, r}
		}()
	}
	for range ask {
		a := <-ch
		if a.AskResp == nil {
			continue
		}
		if len(a.Sets) > 0 {
			n.mu.Lock()
			old := n.outdated(a.Sets[0].Set.Cluster, a.ID)
			n.mu.Unlock()
			if old {
				return nil
			}
		}
		// One that knows of no set yet belongs to no cluster: it is new, or has
		// lost its data, and its list may be another by now.
		if len(a.Sets) > 0 && len(mine) > 0 && !mine[0].Set.sameCluster(a.Sets[0].Set.Cluster, a.Sets[0].Set.Founders) {
			n.warnOther(a.from)
			continue
		}
		out = append(out, a)
		n.sawEpoch(a.Self.Promised)
	}
	return out
}

// warnOther says once that somebody isn't of this cluster.
func (n *Node) warnOther(m Member) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.odd != m {
		n.odd = m
		n.log.Warn("a master that was asked is of another cluster, or was configured with another list of masters", "asked", m.ID, "at", m.Addr)
	}
}

// witnessLoop has the others remember what this master has, and finds out when
// the cluster goes on without it.
func (n *Node) witnessLoop() {
	for n.sleep(n.cfg.WitnessEvery) {
		if !n.Ready() {
			continue
		}
		answers := n.askAll(true)
		n.mu.Lock()
		if n.votes() {
			sets := n.learnFrom(answers)
			if n.began() && sets[0].Set.Next > n.founding.Next {
				n.forget("")
			}
			if m, ok := sets.find(n.cfg.ID); !ok || m.Number != n.hs.Number {
				n.leave()
			}
		}
		n.mu.Unlock()
	}
}

// learnFrom returns the sets that count by what the others said, and notes
// their members, to be asked next time. mu is held.
func (n *Node) learnFrom(answers []answer) Sets {
	all, upTo := []Sets{n.known()}, n.commit
	for _, a := range answers {
		all = append(all, a.Sets)
		upTo = max(upTo, a.Commit)
		if a.Numbered {
			n.hear(Member{a.Number, a.ID, a.from.Addr}) // it is there for certain
		}
		for _, m := range a.Moved {
			if len(n.heard) < 64 {
				n.heard[m.Addr] = m // to be tried too
			}
		}
	}
	sets := relevant(upTo, all...)
	if len(sets) == 2 { // who knew that the second was undone may have lost its disk
		x := sets[1]
		if x.replacedIn(n.cfg.Storage.Last(), all[0]) || slices.ContainsFunc(answers, func(a answer) bool { return x.replacedIn(a.Self.Last, a.Sets) }) {
			sets = sets[:1]
		}
	}
	if len(sets) == 0 && n.founding.Members != nil {
		// Only when nobody knows better: a master that lost its disk just after the
		// cluster began may have come back with another list.
		sets = Sets{{Set: n.founding}}
	}
	for _, x := range sets {
		for _, m := range x.Set.Members {
			if !n.known().has(m.Number) {
				n.hear(m)
			}
		}
	}
	return sets
}

// joinLoop finds out whether this master is one of the cluster's, and whether
// its data can be relied on.
func (n *Node) joinLoop() {
	wait := 20 * time.Millisecond
	for {
		answers := n.askAll(false)
		n.mu.Lock()
		done, err := n.joinLocked(answers)
		done = done && n.mode != modeRecovering // it may be removed meanwhile
		if n.mode == modeOutside {
			wait = n.cfg.WitnessEvery
		}
		target := n.target
		n.mu.Unlock()
		if err == nil && target != nil {
			n.pull(answers, *target)
		}
		if passing(err) {
			done = false // there may be some later
		} else if err != nil {
			n.log.Error("starting failed", "error", err)
			return
		}
		if done {
			select {
			case <-n.rejoin:
			case <-n.ctx.Done():
				return
			}
			wait = 20 * time.Millisecond
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
			wait = min(wait*2, time.Second)
		case <-n.rejoin:
			wait = 20 * time.Millisecond
		case <-n.ctx.Done():
			return
		}
		t.Stop()
	}
}

// pull copies what a recovering master lacks from whoever has the newest log.
// The active master would send it too, but there may be none without this one:
// of two masters both are needed to have one. The newest log has all that was
// committed, for the same reason as when a master takes over.
func (n *Node) pull(answers []answer, target Position) {
	var from *answer
	for i, a := range answers {
		if a.Numbered && !a.Self.Last.Less(target) && (from == nil || from.Self.Last.Less(a.Self.Last)) {
			from = &answers[i]
		}
	}
	n.mu.Lock()
	last := n.cfg.Storage.Last()
	n.mu.Unlock()
	if from == nil || from.Self.Last.Less(last) {
		return
	}
	peer := Member{from.Number, from.ID, from.from.Addr}
	if err := n.copyLog(n.ctx, nil, peer, target); err != nil {
		n.log.Debug("copying the log failed", "from", peer.ID, "error", err)
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.mode == modeRecovering && n.target != nil && *n.target == target {
		n.recovered()
	}
}

// about returns what m said, if it did, and whether it has been offered a later
// number than m has. That can only be if m's was undone or removed, and then it
// can't answer for what it did by that one. One without a number has just lost
// its data, and says so itself.
func about(answers []answer, m Member) (r *AskResp, forgot bool) {
	for _, a := range answers {
		if a.ID == m.ID && a.Numbered && a.Number == m.Number {
			return a.AskResp, false
		} else if a.ID == m.ID && (!a.Numbered || a.Number > m.Number) {
			r, forgot = a.AskResp, a.Numbered
		}
	}
	return r, forgot
}

func (n *Node) joinLocked(answers []answer) (done bool, err error) {
	if n.failed != nil {
		return true, n.failed
	}
	if n.mode >= modeFollowing {
		return true, nil
	}
	sets := n.learnFrom(answers)
	me, in := sets.find(n.cfg.ID)
	if !in {
		if n.mode != modeOutside {
			n.log.Info("not one of the cluster's masters: waiting to be added")
			n.mode, n.target = modeOutside, nil
		}
		return false, nil
	}
	n.joining = sets[0].Set
	hs := n.hs
	if hs.Numbered && hs.Number != me.Number {
		if hs.Number > me.Number && (len(sets) > 1 || !sets.quorum(func(num uint32) bool {
			return num == me.Number || slices.ContainsFunc(answers, func(a answer) bool { return a.Numbered && a.Number == num })
		})) {
			return false, nil // about to be added with that one
		}
		// The data is from before this master was removed and added again.
		n.log.Warn("this master's data is from before it was added")
		hs.Numbered = false
	}
	if !hs.Numbered {
		// It has this number, and forgot all it did with it.
		hs.Number, hs.Numbered, hs.Recovering, hs.Tail = me.Number, true, true, false
		if sets[0].At != (Position{}) { // or it may be a new cluster, and the list not final
			if err := n.save(hs); err != nil {
				return true, err
			}
		}
		n.mode = modeRecovering
	} else if n.mode == modeOutside {
		n.mode, n.target, n.forgot = modeStarting, nil, nil
		if hs.Recovering {
			n.mode = modeRecovering
		}
	}
	others := sets.others(me.Number)
	// A majority of its own may be from when it was the only master. Any others
	// that know it have made themselves heard by then.
	listened := time.Since(n.begun) >= 2*n.cfg.WitnessEvery
	last, promised := n.cfg.Storage.Last(), n.promised.Load()

	if n.cfg.TrustData && listened {
		n.log.Warn("taking part with data that may be incomplete, as told to", "at", last)
		return true, n.join(hs, sets)
	}
	if n.mode == modeStarting && len(n.known()) == 0 && sets[0].At != (Position{}) {
		// Nobody is added before it has caught up, so this one had more. It
		// doesn't even know which cluster it is in, and then the others may not
		// say what they remember of it.
		n.log.Warn("this master's data is older than what it had before: it has nothing, and is one of the cluster's")
		hs.Recovering, hs.Tail = true, false
		if err := n.save(hs); err != nil {
			return true, err
		}
		n.mode = modeRecovering
	}
	if n.mode == modeStarting {
		counted := map[uint32]bool{me.Number: true}
		for _, a := range answers {
			if a.Recovering && !a.Tail {
				continue
			}
			if m, ok := sets.number(a.Number); ok && a.Numbered && m.ID == a.ID {
				counted[a.Number] = true
			}
			if a.Known && (promised < a.You.Promised || last.Less(a.You.Last) && hs.Gone.Less(a.You.Last)) {
				n.log.Warn("this master's data is older than what it had before", "witness", a.ID,
					"has", last, "had", a.You.Last, "promised", promised, "had_promised", a.You.Promised)
				hs.Recovering, hs.Tail = true, false
				if err := n.save(hs); err != nil {
					return true, err
				}
				n.mode = modeRecovering
				return false, nil
			}
		}
		if !sets.quorum(func(num uint32) bool { return counted[num] }) || len(counted) == 1 && !listened {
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
	// Every other one is all in the newest set that is known to be committed, and
	// in any after it. docs/design.md says why nobody else can have asked.
	//
	// If the one that asked has forgotten too, what a majority acknowledged is
	// still on another, as long as fewer than a majority have forgotten. That
	// other one may have answered here before it acknowledged, so the answers
	// used are from a round begun after the forgetful ones were known.
	//
	// Masters that lost only the end of their logs, to a power cut, don't count
	// against that limit: with all of them answering, whatever is left on any is
	// found. If more were cut off at once than may fail, that is all there is.
	if n.target != nil {
		return true, nil
	}
	forgot, wiped := map[uint32]bool{}, map[uint32]bool{me.Number: !hs.Tail}
	empty, usable, settled := last == Position{}, true, n.forgot != nil
	target := Position{}
	for _, m := range others {
		a, gone := about(answers, m)
		if a == nil {
			n.forgot = nil
			return false, nil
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
		case a.Recovering || gone:
			forgot[m.Number] = true
			settled = settled && n.forgot[m.Number]
			wiped[m.Number] = gone || !a.Tail
		case !a.Ready && !a.Waiting:
			usable = false
		}
	}
	for _, x := range sets {
		c := 0
		for _, m := range x.Set.Members {
			if wiped[m.Number] {
				c++
			}
		}
		usable = usable && c < x.Set.majority()
	}
	n.forgot = forgot
	hs.Promised = promised
	// Others go on remembering, until they are told what it has now, what it had
	// before. Whoever wrote entries that far has answered, and has none of them,
	// and with the promise just taken nobody can write them again.
	for _, a := range answers {
		if a.Known && hs.Gone.Less(a.You.Last) {
			hs.Gone = a.You.Last
		}
	}
	switch {
	case !settled:
	case empty && sets[0].At == Position{}:
		// Nothing was ever written: a new cluster. All have to begin it with the
		// same list.
		for _, m := range others {
			if a, _ := about(answers, m); a.Founders != sets[0].Set.Founders {
				go n.warnOther(m)
				return false, nil
			}
		}
		if !listened {
			return false, nil
		}
		n.log.Info("in a new cluster")
		return true, n.join(hs, sets)
	case usable:
		if hs.Tail && !last.Less(target) {
			return true, n.join(hs, sets) // nobody has anything newer
		}
		was := n.sets
		n.begin(&hs, sets)
		if err := n.save(hs); err != nil {
			n.sets = was
			return true, err
		}
		n.target = &target
		n.log.Info("recovering", "from", last, "to", target, "promised", promised)
		return true, nil
	}
	return false, nil
}

// begin takes the set a cluster begins with, while there is none in the log. mu
// is held.
func (n *Node) begin(hs *HardState, sets Sets) {
	if len(n.sets) == 0 && sets[0].At == (Position{}) {
		hs.Founding = string(sets[0].Set.encode())
		n.sets = Sets{sets[0]}
	}
}

// join begins taking part. mu is held.
func (n *Node) join(hs HardState, sets Sets) error {
	hs.Recovering, hs.Tail = false, false
	was := n.sets
	n.begin(&hs, sets)
	if err := n.save(hs); err != nil {
		n.sets = was
		return err
	}
	n.mode, n.target = modeFollowing, nil
	n.log.Info("ready", "at", n.cfg.Storage.Last(), "promised", hs.Promised)
	return nil
}
