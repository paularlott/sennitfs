package mlog

import (
	"errors"
	"fmt"
	"time"
)

// HandlePrepare answers a master that is taking over.
func (n *Node) HandlePrepare(r *PrepareReq) (*PrepareResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.check(&r.Head); err != nil {
		return nil, err
	}
	// One that has been removed doesn't get to disturb the others.
	if n.removed(r.From.Number) {
		return nil, fmt.Errorf("master %s was removed from the cluster", r.From.ID)
	}
	n.seen = max(n.seen, r.Epoch)
	// One that may lack its last entries, but knows how far they went, can
	// promise a master that has them all. Nothing it says of its own log counts.
	trusted := n.votes() || n.failed == nil && n.mode == modeRecovering && n.hs.Tail && n.target != nil && !r.Last.Less(*n.target)
	if !trusted || r.Epoch <= n.promised.Load() {
		return &PrepareResp{Promised: n.promised.Load()}, nil
	}
	if err := n.promiseLocked(r.Epoch); err != nil {
		return nil, err
	}
	n.leader = Member{}
	return &PrepareResp{OK: true, Promised: r.Epoch, Last: n.cfg.Storage.Last()}, nil
}

// removed says whether a number was once a master's and certainly isn't now.
func (n *Node) removed(number uint32) bool {
	k := n.known()
	return len(k) > 0 && !k.has(number) && number < k[0].Set.Next
}

// hear remembers how to reach somebody who may know more than this one.
func (n *Node) hear(m Member) {
	if m.ID == n.cfg.ID || m.Addr == "" {
		return
	}
	if k, ok := n.known().number(m.Number); ok && k.ID == m.ID {
		if delete(n.moved, m.Number); k.Addr != m.Addr {
			n.moved[m.Number] = m.Addr
		}
	} else if len(n.heard) < 64 {
		n.heard[m.Addr] = m
	}
}

// at returns m with the address to reach it at. The one in the set is behind
// when it has moved, and it may take this very master to change that.
func (n *Node) at(m Member) Member {
	if a, ok := n.moved[m.Number]; ok {
		m.Addr = a
	}
	return m
}

// others are those to talk to. mu is held.
func (n *Node) others(s Sets) []Member {
	l := s.others(n.hs.Number)
	for i := range l {
		l[i] = n.at(l[i])
	}
	return l
}

// check refuses what isn't meant for this master or can't be right: from
// another cluster, for one that had this name or address before, or with an
// epoch that isn't the sender's to use.
func (n *Node) check(h *Head) error {
	if n.failed != nil {
		return n.failed
	}
	if n.outdated(h.Cluster, h.From.ID) {
		return fmt.Errorf("master %s is of the cluster before it was rescued", n.cfg.ID)
	}
	if k := n.known(); len(k) > 0 {
		if !k[0].Set.sameCluster(h.Cluster, h.Founders) {
			return fmt.Errorf("master %s is in another cluster than %s, or was configured with another list of masters", n.cfg.ID, h.From.ID)
		}
		if m, ok := k.newest().number(h.From.Number); ok && m.ID != h.From.ID {
			return fmt.Errorf("master %s has the number of %s", h.From.ID, m.ID)
		}
		if h.Cluster != "" && !k.has(h.From.Number) && n.began() {
			if err := n.forget(h.From.ID); err != nil {
				return err
			}
		}
	}
	n.hear(h.From)
	if uint32(h.Epoch%epochSlots) != h.From.Number {
		return fmt.Errorf("epoch %d doesn't belong to master %q", h.Epoch, h.From.ID)
	}
	if !n.hs.Numbered || n.hs.Number != h.To {
		return fmt.Errorf("this is meant for another master %s, or for the data it had before", n.cfg.ID)
	}
	return nil
}

// began says whether this master began a new cluster and has nothing in its log
// yet.
func (n *Node) began() bool {
	k := n.known()
	return len(k) == 1 && k[0].Set.Cluster == "" && n.cfg.Storage.Last() == Position{}
}

// forget is for a master that lost its data and began a new cluster, as it was
// once configured, when the one it was in has grown since and goes on. It is
// one that has to recover. mu is held.
func (n *Node) forget(from string) error {
	n.log.Warn("this master has lost its data: others know it from before", "from", from)
	n.stepDownLocked("not a new cluster")
	hs := n.hs
	hs.Recovering, hs.Tail, hs.Numbered, hs.Founding = true, false, false, ""
	if err := n.save(hs); err != nil {
		return err
	}
	n.sets, n.life = nil, newDisk()
	n.enter(modeRecovering)
	return nil
}

// learn has this master take the number it is to be added with. It hasn't
// acknowledged anything under that one, so there is nothing it can have
// forgotten, whatever it was before. mu is held.
func (n *Node) learn(r *AppendReq) error {
	if n.failed != nil || r.Learner == 0 || r.Learner != n.life || n.hs.Numbered && n.hs.Number >= r.To || r.Epoch < n.promised.Load() {
		return n.failed
	}
	if k := n.known(); len(k) > 0 && !k[0].Set.sameCluster(r.Cluster, r.Founders) {
		return nil // check says so
	}
	n.stepDownLocked("to be added anew")
	hs := n.hs
	hs.Number, hs.Numbered, hs.Recovering, hs.Tail = r.To, true, false, false
	if err := n.save(hs); err != nil {
		return err
	}
	n.log.Info("catching up, to be added", "to", r.From.ID)
	// It asks the others from now on whether it was added: the active master may
	// die before it says so, and need this one's promise to go on.
	n.enter(modeOutside)
	return nil
}

// enter has the join loop find out how things stand. mu is held.
func (n *Node) enter(m mode) {
	n.mode, n.target, n.forgot = m, nil, nil
	select {
	case n.rejoin <- struct{}{}:
	default:
	}
}

// HandleConfirm answers whether an epoch can still be the newest.
func (n *Node) HandleConfirm(r *ConfirmReq) (*ConfirmResp, error) {
	// promised is read without mu, which may be held across a slow write. One
	// being written isn't answered for yet, so the older value is right.
	n.mu.Lock()
	err := n.check(&r.Head)
	votes := n.votes() || n.mode == modeRecovering && n.hs.Tail // which has all its promises
	n.mu.Unlock()
	if err != nil {
		return nil, err
	}
	p := n.promised.Load()
	return &ConfirmResp{OK: votes && p <= r.Epoch, Promised: p}, nil
}

// HandleAppend takes entries from the active master.
func (n *Node) HandleAppend(r *AppendReq) (*AppendResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.learn(r); err != nil {
		return nil, err
	}
	if p := n.promised.Load(); r.Learner != 0 && r.Learner == n.life && r.Epoch < p {
		return &AppendResp{Promised: p}, nil // it takes a higher epoch to add this one
	}
	if err := n.check(&r.Head); err != nil {
		return nil, err
	}
	n.seen = max(n.seen, r.Epoch)
	promised := n.promised.Load()
	if r.Epoch < promised {
		return &AppendResp{Promised: promised}, nil
	}
	if n.mode == modeStarting || (n.mode == modeRecovering && n.target == nil) {
		// It isn't known yet what it must not accept.
		return nil, fmt.Errorf("master %s is still starting", n.cfg.ID)
	}
	// The sender holds this epoch by a majority's promise, so this follows it
	// too. No other master can hold the same one.
	if err := n.promiseLocked(r.Epoch); err != nil {
		return nil, err
	}
	n.leader, n.heardAt = r.From, time.Now()
	if r.NeedSnapshot {
		n.pullSnapshotLocked(r.From)
		return &AppendResp{Promised: r.Epoch, Hint: n.cfg.Storage.Last().Index + 1}, nil
	}

	if hint, ok, err := n.appendLocked(r.Prev, r.Entries); errors.Is(err, ErrNoRoom) {
		return &AppendResp{Promised: r.Epoch, Room: None, NoRoom: true, Votes: n.votes()}, nil
	} else if err != nil {
		return nil, err
	} else if !ok {
		return &AppendResp{Promised: r.Epoch, Hint: hint}, nil
	}
	match := r.Prev.Index + uint64(len(r.Entries))
	// Only what matches the active master's log says how far this one has got:
	// old entries of its own beyond that may be on their way out.
	matchEpoch, _ := n.cfg.Storage.EpochAt(match)
	if n.mode == modeRecovering && !(Position{Epoch: matchEpoch, Index: match}).Less(*n.target) {
		if err := n.recovered(); err != nil {
			return nil, err
		}
	}
	n.commitLocked(min(r.Commit, match))
	if l := len(n.sets); n.mode == modeOutside && l > 0 {
		if n.in(n.sets[l-1].Set) {
			n.log.Info("this master is one of the cluster's now")
			n.enter(modeStarting)
			if n.hs.Recovering {
				n.enter(modeRecovering)
			}
		}
	}
	return &AppendResp{OK: true, Promised: r.Epoch, Match: match, Votes: n.votes(), Room: n.ownRoom()}, nil
}

// appendLocked adds entries after prev, if prev is in this log, replacing any
// that differ. When it isn't, hint is the index to send from next.
func (n *Node) appendLocked(prev Position, entries []Entry) (hint uint64, ok bool, err error) {
	s := n.cfg.Storage
	base, last := s.Base(), s.Last()
	if prev.Index < base.Index {
		// What the base covers was committed, so it is the same everywhere.
		skip := min(base.Index-prev.Index, uint64(len(entries)))
		if skip == uint64(len(entries)) {
			return base.Index + 1, len(entries) > 0, nil
		}
		prev, entries = entries[skip-1].pos(), entries[skip:]
	}
	if prev.Index > last.Index {
		return last.Index + 1, false, nil
	}
	if e, found := s.EpochAt(prev.Index); !found || e != prev.Epoch {
		if prev.Index <= n.commit {
			return 0, false, n.failLocked(fmt.Errorf("entry %v contradicts a committed one of epoch %d", prev, e))
		}
		// Skip back over the whole of the conflicting epoch.
		i := prev.Index
		for i > n.commit+1 {
			if pe, f := s.EpochAt(i - 1); !f || pe != e {
				break
			}
			i--
		}
		return max(i, base.Index+1), false, nil
	}
	for i, e := range entries {
		if have, found := s.EpochAt(e.Index); found && have == e.Epoch {
			continue
		}
		if e.Index <= n.commit {
			return 0, false, n.failLocked(fmt.Errorf("entry %v would replace a committed one", e.pos()))
		}
		if err := n.write(entries[i:]); err != nil {
			return 0, false, err
		}
		break
	}
	return 0, true, nil
}

// HandleFetch gives entries to a master taking over in an epoch promised here,
// or to one that recovers.
func (n *Node) HandleFetch(r *FetchReq) (*FetchResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.check(&r.Head); err != nil {
		return nil, err
	}
	if !r.Recovering && (!n.votes() || r.Epoch != n.promised.Load()) {
		return &FetchResp{Promised: n.promised.Load()}, nil
	}
	s := n.cfg.Storage
	if s.Last().Less(r.Best) { // its disk was replaced since: what it has may never have been committed
		return nil, fmt.Errorf("master %s no longer has the log up to %v", n.cfg.ID, r.Best)
	}
	resp := &FetchResp{Promised: r.Epoch}
	if r.Prev.Index < s.Base().Index {
		resp.NeedSnapshot = true
		return resp, nil
	}
	if r.Prev.Index > s.Last().Index {
		resp.Hint = s.Last().Index
		return resp, nil
	}
	if e, ok := s.EpochAt(r.Prev.Index); !ok || e != r.Prev.Epoch {
		resp.Hint = r.Prev.Index - 1
		return resp, nil
	}
	resp.OK = true
	if r.Prev.Index < s.Last().Index {
		entries, err := s.Read(r.Prev.Index+1, n.cfg.BatchBytes)
		if err != nil {
			return nil, err
		}
		resp.Entries = entries
	}
	return resp, nil
}

func witnessOf(number uint32) string { return fmt.Sprintf("#%d", number) }

// HandleAsk answers a master that is starting or telling what it has.
func (n *Node) HandleAsk(r *AskReq) (*AskResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.failed != nil {
		return nil, n.failed
	}
	if n.outdated(r.Cluster, r.From.ID) && n.failed != nil {
		return nil, n.failed
	}
	s, k := n.cfg.Storage, n.known()
	out := &AskResp{ID: n.cfg.ID, Number: n.hs.Number, Numbered: n.hs.Numbered, Disk: n.life, Founders: n.founding.Founders, Sets: k, Commit: n.commit,
		Self:       Witness{Promised: n.promised.Load(), Last: s.Last()},
		Recovering: n.hs.Recovering, Tail: n.hs.Tail, Ready: n.votes(),
		Waiting: n.mode == modeOutside && n.hs.Numbered && !n.hs.Recovering,
	}
	for num, addr := range n.moved {
		if m, ok := k.number(num); ok {
			out.Moved = append(out.Moved, Member{num, m.ID, addr})
		}
	}
	if len(k) > 0 {
		out.Founders = k[0].Set.Founders
		// One without a number is of no cluster yet, and may learn of this one.
		if r.Numbered && !k[0].Set.sameCluster(r.Cluster, r.Founders) {
			// One from before a rescue is told, so that it stops.
			if r.Cluster != "" && !Replaces(k[0].Set.Cluster, r.Cluster) {
				return nil, fmt.Errorf("master %s is in another cluster than %s", n.cfg.ID, r.From.ID)
			}
			n.hear(r.From)
			return out, nil
		}
	}
	n.hear(r.From)
	n.seen = max(n.seen, r.Self.Promised)
	from := r.From.Number
	if !r.Numbered {
		m, ok := k.find(r.From.ID)
		if !ok {
			return out, nil
		}
		from = m.Number
	} else if m, ok := k.number(from); ok && m.ID != r.From.ID {
		return out, nil // it was never added, and the number went to another
	}
	known, ok := s.Witness(witnessOf(from))
	if r.Tell {
		w := known
		w.Promised = max(w.Promised, r.Self.Promised)
		if w.Last.Less(r.Self.Last) {
			w.Last = r.Self.Last
		}
		if !ok || w != known {
			if err := s.SaveWitness(witnessOf(from), w); err != nil {
				return nil, n.failLocked(err)
			}
			known, ok = w, true
		}
	}
	if n.term != nil && n.term.peers[from] != nil {
		// What it acknowledged to this one is known here before it is written
		// down as a witness's knowledge.
		if m := n.term.peers[from].match; m > 0 {
			if e, found := s.EpochAt(m); found {
				if p := (Position{Epoch: e, Index: m}); known.Last.Less(p) {
					known.Last = p
				}
				known.Promised = max(known.Promised, n.term.epoch)
				ok = true
			}
		}
	}
	out.Known, out.You = ok, known
	return out, nil
}

// commitLocked moves the commit index forward.
func (n *Node) commitLocked(index uint64) {
	if index <= n.commit {
		return
	}
	n.commit = index
	n.settle()
	select {
	case n.applyCh <- struct{}{}:
	default:
	}
}
