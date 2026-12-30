package mlog

import "fmt"

// A history is one cluster's log from its beginning. When all masters were lost
// and one was made again from a copy of the metadata, that begins another: what
// the old masters did after the copy isn't in it, so nothing they say may count
// in it any more. Its name sorts after those of the ones before, "" being the
// first. Masters of different histories don't talk to each other, and those of
// the older one stop for good.
//
// A new, empty master has none until it joins others.

// NewHistory names a history that begins at a position.
func NewHistory(at Position, random string) string {
	return fmt.Sprintf("%016x-%s", at.Epoch, random)
}

// History returns the name of this master's, and false if it has none yet.
func (n *Node) History() (string, bool) {
	if h := n.history.Load(); h != nil {
		return *h, true
	}
	return "", false
}

// adopt has a new master belong to a history from now on.
func (n *Node) adopt(history string) error {
	if _, has := n.History(); has {
		return nil
	}
	if n.cfg.Adopt != nil {
		if err := n.cfg.Adopt(history); err != nil {
			return n.failLocked(err)
		}
	}
	n.history.Store(&history)
	return nil
}

// agree finds the one history of this master and all that answered.
func (n *Node) agree(answers map[string]*AskResp) (string, bool) {
	history, has := n.History()
	for peer, a := range answers {
		if a.New {
			continue
		}
		if has && a.History != history {
			n.log.Warn("masters are of different histories, waiting until they aren't", "peer", peer)
			return "", false
		}
		history, has = a.History, true
	}
	return history, true
}

// Replaced ends this master's part: the cluster was rescued from a copy, and
// goes on in a newer history without what this one has.
func (n *Node) Replaced() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.failed == nil {
		n.failed = fmt.Errorf("the cluster was rescued from a copy of its metadata, and this master's data is from before that")
		n.log.Error("this master no longer takes part. To have it join, stop it and move its data away", "why", n.failed)
		n.stepDownLocked("replaced")
	}
}

// Meet decides about another master's request: nil if it may be answered. ours is
// the history to answer with when the other one's is over.
func (n *Node) Meet(theirs string, has bool) (ours string, err error) {
	history, ok := n.History()
	switch {
	case !ok || !has || theirs == history:
		return "", nil
	case theirs > history:
		n.Replaced()
		return "", errReplaced
	}
	return history, errReplaced
}
