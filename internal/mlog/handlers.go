package mlog

import "fmt"

// HandlePrepare answers a master that is taking over.
func (n *Node) HandlePrepare(r *PrepareReq) (*PrepareResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.checkEpoch(r.From, r.Epoch); err != nil {
		return nil, err
	}
	n.seen = max(n.seen, r.Epoch)
	// One that may lack its last entries, but knows how far they went, can
	// promise a master that has them all. Nothing it says of its own log counts.
	trusted := n.votes() || n.failed == nil && n.tail && n.target != nil && !r.Last.Less(*n.target)
	if !trusted || r.Epoch <= n.promised.Load() {
		return &PrepareResp{Promised: n.promised.Load()}, nil
	}
	if err := n.promiseLocked(r.Epoch); err != nil {
		return nil, err
	}
	n.leader = ""
	return &PrepareResp{OK: true, Promised: r.Epoch, Last: n.cfg.Storage.Last()}, nil
}

// checkEpoch refuses an epoch that isn't the sender's to use, which can only
// come from masters configured differently.
func (n *Node) checkEpoch(from string, epoch uint64) error {
	if i := int(epoch % epochSlots); i >= len(n.cfg.Members) || n.cfg.Members[i] != from {
		return fmt.Errorf("epoch %d doesn't belong to master %q: is the list of masters the same on each?", epoch, from)
	}
	return nil
}

// HandleConfirm answers whether an epoch can still be the newest.
func (n *Node) HandleConfirm(r *ConfirmReq) (*ConfirmResp, error) {
	// promised is read without mu, which may be held across a slow write. One
	// being written isn't answered for yet, so the older value is right.
	n.mu.Lock()
	votes := n.votes() || n.failed == nil && n.tail // which has all its promises
	n.mu.Unlock()
	p := n.promised.Load()
	return &ConfirmResp{OK: votes && p <= r.Epoch, Promised: p}, nil
}

// HandleAppend takes entries from the active master.
func (n *Node) HandleAppend(r *AppendReq) (*AppendResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.failed != nil {
		return nil, n.failed
	}
	if err := n.checkEpoch(r.From, r.Epoch); err != nil {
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
	n.leader = r.From
	if r.NeedSnapshot {
		n.pullSnapshotLocked(r.From)
		return &AppendResp{Promised: r.Epoch, Hint: n.cfg.Storage.Last().Index + 1}, nil
	}

	if hint, ok, err := n.appendLocked(r.Prev, r.Entries); err != nil {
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
	return &AppendResp{OK: true, Promised: r.Epoch, Match: match, Votes: n.votes()}, nil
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
		if err := s.Append(entries[i:]); err != nil {
			return 0, false, n.failLocked(err)
		}
		break
	}
	return 0, true, nil
}

// HandleFetch gives entries to a master taking over in an epoch promised here.
func (n *Node) HandleFetch(r *FetchReq) (*FetchResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.votes() || r.Epoch != n.promised.Load() {
		return &FetchResp{Promised: n.promised.Load()}, nil
	}
	s := n.cfg.Storage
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

// HandleAsk answers a master that is starting or telling what it has.
func (n *Node) HandleAsk(r *AskReq) (*AskResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.failed != nil {
		return nil, n.failed
	}
	s := n.cfg.Storage
	n.seen = max(n.seen, r.Self.Promised)
	known, ok := s.Witness(r.From)
	if r.Tell {
		w := known
		w.Promised = max(w.Promised, r.Self.Promised)
		if w.Last.Less(r.Self.Last) {
			w.Last = r.Self.Last
		}
		if !ok || w != known {
			if err := s.SaveWitness(r.From, w); err != nil {
				return nil, n.failLocked(err)
			}
			known, ok = w, true
		}
	}
	if n.term != nil {
		// What it acknowledged to this one is known here before it is written
		// down as a witness's knowledge.
		if m := n.term.match[r.From]; m > 0 {
			if e, found := s.EpochAt(m); found {
				if p := (Position{Epoch: e, Index: m}); known.Last.Less(p) {
					known.Last = p
				}
				known.Promised = max(known.Promised, n.term.epoch)
				ok = true
			}
		}
	}
	history, old := n.History()
	return &AskResp{
		History: history, New: !old,
		Founded:    n.mode != modeRecovering && n.cfg.Founded != Position{} && s.Last() == n.cfg.Founded,
		Self:       Witness{Promised: n.promised.Load(), Last: s.Last()},
		Recovering: n.mode == modeRecovering, Tail: n.tail,
		Ready: n.votes(),
		Known: ok, You: known,
	}, nil
}

// commitLocked moves the commit index forward.
func (n *Node) commitLocked(index uint64) {
	if index <= n.commit {
		return
	}
	n.commit = index
	select {
	case n.applyCh <- struct{}{}:
	default:
	}
}
