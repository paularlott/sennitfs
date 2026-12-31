package mlog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"time"
)

// Member is one of the masters.
type Member struct {
	// Number makes its epochs its own. It is never given to another, nor to a
	// machine that comes in place of this one, so what was said by or about the
	// one before can't be taken for this one's.
	Number uint32
	ID     string
	Addr   string
}

// Set is who the masters are. It is an entry in the log.
type Set struct {
	// Cluster is made up with the first set that is logged, "" before that.
	Cluster string
	// Founders is a digest of the list that the cluster was begun with. It tells
	// clusters apart until the first set is logged.
	Founders string
	Next     uint32 // the lowest number never given to anybody
	Members  []Member
}

func (s Set) number(n uint32) (Member, bool) {
	i := slices.IndexFunc(s.Members, func(m Member) bool { return m.Number == n })
	if i < 0 {
		return Member{}, false
	}
	return s.Members[i], true
}

func (s Set) named(id string) (Member, bool) {
	i := slices.IndexFunc(s.Members, func(m Member) bool { return m.ID == id })
	if i < 0 {
		return Member{}, false
	}
	return s.Members[i], true
}

func (s Set) majority() int { return len(s.Members)/2 + 1 }

// sameCluster says whether two sets can be of one cluster.
func (s Set) sameCluster(cluster, founders string) bool {
	if s.Cluster != "" && cluster != "" {
		return s.Cluster == cluster
	}
	return s.Founders == founders
}

func (s Set) encode() []byte {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err) // there is nothing in it that can't be
	}
	return b
}

func decodeSet(b []byte) (s Set, err error) {
	if err = json.Unmarshal(b, &s); err == nil && len(s.Members) == 0 {
		err = errors.New("a set of masters without any")
	}
	return s, err
}

// Found makes the set a new cluster begins with, of its configured masters.
func Found(masters []Member) Set {
	s := Set{Next: uint32(len(masters))}
	h := sha256.New()
	for i, m := range masters {
		m.Number = uint32(i)
		s.Members = append(s.Members, m)
		fmt.Fprintf(h, "%q ", m.ID)
	}
	s.Founders = hex.EncodeToString(h.Sum(nil)[:16])
	return s
}

// Stated is a set and where in the log it is, the zero position for the one a
// cluster begins with.
type Stated struct {
	At  Position
	Set Set
}

// Sets are those that count, as far as one master knows: the newest one known
// to be committed and, if there is one, the one after it, which may be.
type Sets []Stated

func (s Sets) newest() Set { return s[len(s)-1].Set }

// relevant puts together what several masters know: the newest set that any
// knows to be committed, and what may have been committed after it. The log is
// known to be committed up to an index: a set before that which isn't among the
// committed ones was undone.
//
// Of the others only the last counts. It was only proposed after an entry of its
// own epoch was committed, and the set before it in that log: see change. So
// each earlier one is either in that log, and then no longer the newest, or can't
// be committed any more. Its log may be with one that isn't a master any longer
// for good. This isn't so for the sets that the log begins with, as those are
// proposed before anything is committed.
func relevant(upTo uint64, all ...Sets) (out Sets) {
	for _, s := range all {
		if len(s) > 0 && (out == nil || out[0].At.Less(s[0].At)) {
			out = Sets{s[0]}
		}
	}
	for _, s := range all {
		for _, x := range s {
			if out[0].At.Less(x.At) && x.At.Index > upTo && !slices.ContainsFunc(out, func(o Stated) bool { return o.At == x.At }) {
				out = append(out, x)
			}
		}
	}
	if len(out) > 2 && out[0].At != (Position{}) {
		last := slices.MaxFunc(out[1:], func(a, b Stated) int {
			if a.At.Less(b.At) {
				return -1
			}
			return 1
		})
		out = Sets{out[0], last}
	}
	return out
}

// replacedIn says whether a log that ends at last, with these sets, shows that x
// can't be committed. It has an entry of a later epoch at that index or after it,
// so up to there it is as the active master of that epoch had it, and that one had
// all that was committed. If x isn't in it, nor a set after it, x wasn't.
func (x Stated) replacedIn(last Position, sets Sets) bool {
	return len(sets) > 0 && last.Epoch > x.At.Epoch && last.Index >= x.At.Index && sets[len(sets)-1].At.Less(x.At)
}

// find returns the member with a name in the newest of the sets that has one.
func (s Sets) find(id string) (m Member, ok bool) {
	for _, x := range slices.Backward(s) {
		if m, ok = x.Set.named(id); ok {
			return m, true
		}
	}
	return m, false
}

func (s Sets) number(num uint32) (m Member, ok bool) {
	for _, x := range slices.Backward(s) {
		if m, ok = x.Set.number(num); ok {
			return m, true
		}
	}
	return m, false
}

func (s Sets) has(num uint32) bool { _, ok := s.number(num); return ok }

// others lists everybody in any of the sets but one, with the newest address.
func (s Sets) others(number uint32) (out []Member) {
	for _, x := range slices.Backward(s) {
		for _, m := range x.Set.Members {
			if m.Number != number && !slices.ContainsFunc(out, func(o Member) bool { return o.Number == m.Number }) {
				out = append(out, m)
			}
		}
	}
	return out
}

// quorum says whether those that has is true for are a majority of each set.
// While a change isn't known to be committed that is both the old and the new
// one, so whatever others go by, there is always one master in common.
func (s Sets) quorum(has func(number uint32) bool) bool {
	for _, x := range s {
		n := 0
		for _, m := range x.Set.Members {
			if has(m.Number) {
				n++
			}
		}
		if n < x.Set.majority() {
			return false
		}
	}
	return len(s) > 0
}

// known returns the sets that count here. mu is held.
//
// A set is only proposed once the one before it is committed, so there are
// never more than two.
func (n *Node) known() Sets {
	if l := len(n.sets); l > 1 && n.sets[l-1].At.Index > n.commit {
		return slices.Clone(n.sets[l-2:])
	} else if l > 0 {
		return slices.Clone(n.sets[l-1:])
	}
	return nil
}

// noteSets takes in the sets among entries that were just put in the log,
// replacing all from the first one's index on.
func (n *Node) noteSets(entries []Entry) error {
	first := entries[0].Index
	n.sets = slices.DeleteFunc(n.sets, func(s Stated) bool { return s.At.Index >= first && s.At != Position{} })
	for _, e := range entries {
		if !e.Set {
			continue
		}
		s, err := decodeSet(e.Data)
		if err != nil {
			return fmt.Errorf("entry %d: %w", e.Index, err)
		}
		if l := len(n.sets); l > 0 {
			// It couldn't have been proposed otherwise.
			n.commitLocked(n.sets[l-1].At.Index)
		}
		n.sets = append(n.sets, Stated{e.pos(), s})
	}
	return nil
}

// loadSets finds the sets in the state and in the log after it.
func (n *Node) loadSets() error {
	st, store := n.cfg.State, n.cfg.Storage
	n.sets = nil
	at, b, err := st.Set()
	if err != nil {
		return err
	}
	if len(b) > 0 {
		s, err := decodeSet(b)
		if err != nil {
			return err
		}
		n.sets = Sets{{at, s}}
	} else if n.hs.Founding != "" {
		s, err := decodeSet([]byte(n.hs.Founding))
		if err != nil {
			return err
		}
		n.sets = Sets{{Position{}, s}}
	}
	for i := max(st.Applied().Index, store.Base().Index) + 1; i <= store.Last().Index; {
		entries, err := store.Read(i, n.cfg.BatchBytes)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return fmt.Errorf("entry %d is missing from the log", i)
		}
		if err := n.noteSets(entries); err != nil {
			return err
		}
		i += uint64(len(entries))
	}
	return nil
}

// settle notes that the newest set is committed, on disk: after a restart the
// one before it may have nobody left to ask. mu is held.
func (n *Node) settle() {
	if len(n.sets) == 0 {
		return
	}
	at := n.sets[len(n.sets)-1].At.Index
	if at > n.commit || at <= n.hs.Settled {
		return
	}
	hs := n.hs
	hs.Settled = at
	if n.save(hs) != nil {
		return // both sets go on to count
	}
	n.sets = n.sets[len(n.sets)-1:]
	if !n.in(n.sets[0].Set) && n.hs.Numbered && n.mode != modeOutside {
		n.leave()
	}
}

// in says whether this master is in a set. The name counts too: a number that
// was given to one that never got added may be another's.
func (n *Node) in(s Set) bool {
	m, ok := s.number(n.hs.Number)
	return ok && m.ID == n.cfg.ID
}

// leave ends taking part: others go on without this one.
func (n *Node) leave() {
	n.log.Info("this master isn't one of the cluster's any more")
	n.stepDownLocked("removed")
	n.enter(modeOutside)
}

// Masters returns the newest set of masters that is certain, and false if none
// is known here.
func (n *Node) Masters() (s Stated, ok bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if k := n.known(); len(k) > 0 {
		return k[0], true
	}
	return s, false
}

// Hosts returns on how many machines a committed entry is at least, going by the
// masters' addresses.
func (n *Node) Hosts() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.known().hosts()
}

func (s Sets) hosts() (least int) {
	for i, x := range s {
		on := map[string]int{}
		for _, m := range x.Set.Members {
			h, _, err := net.SplitHostPort(m.Addr)
			if err != nil {
				h = m.Addr
			}
			on[h]++
		}
		// At worst a majority is of those that share machines.
		hosts, left := 0, x.Set.majority()
		for _, c := range slices.Backward(slices.Sorted(maps.Values(on))) {
			if left > 0 {
				hosts++
			}
			left -= c
		}
		if i == 0 || hosts < least {
			least = hosts
		}
	}
	return least
}

// crampedFor is how long a master whose disk had no room doesn't try to lead.
const crampedFor = 5 * time.Second

// canLead says why this master can't become active, nil if it can. One that is
// just being added can't until that is certain: somebody who lost his memory
// wouldn't know to ask it.
func (n *Node) canLead() error {
	if !n.votes() {
		return fmt.Errorf("master %s isn't ready: %s", n.cfg.ID, n.mode)
	}
	k := n.known()
	for _, s := range k {
		if !n.in(s.Set) {
			return fmt.Errorf("master %s isn't certain to be in the cluster", n.cfg.ID)
		}
	}
	if len(k) == 0 {
		return errors.New("it isn't known here who the masters are")
	}
	if time.Since(n.cramped) < crampedFor {
		return ErrNoRoom
	}
	return nil
}
