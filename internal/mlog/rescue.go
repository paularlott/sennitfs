package mlog

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// When all masters are lost, one is made again from a copy of the metadata. That
// begins another cluster: what the old masters did after the copy isn't in it,
// so nothing they say may count in it any more. It has that one master, and the
// others are added to it as to any.
//
// The name of a cluster begins with the epoch it was rescued at, 0 if it never
// was. Masters of an earlier one stop for good when they meet one of a later. Of
// two clusters rescued from the same copy, or never, neither gives way: they
// only don't talk to each other.

func newCluster(epoch uint64) string { return fmt.Sprintf("%016x-%s", epoch, rand.Text()) }

// Replaces says whether cluster a was rescued after cluster b began.
func Replaces(a, b string) bool {
	round := func(s string) uint64 {
		s, _, _ = strings.Cut(s, "-")
		n, _ := strconv.ParseUint(s, 16, 64) // 0 for "", of a cluster with no name yet
		return n
	}
	return round(a) > round(b)
}

// Rescued makes the beginning of a cluster from a state that ended at a position
// and had a set of masters in it, nil for none. The new position is where the
// old masters can't have been. What is returned has to be the state's set, and
// the first hard state of the master.
func Rescued(at Position, set []byte, id, addr string) (Position, []byte, HardState, error) {
	s := Set{Next: 64} // 0.1.0 had no higher numbers
	if len(set) > 0 {
		old, err := decodeSet(set)
		if err != nil {
			return at, nil, HardState{}, err
		}
		s.Next = max(s.Next, old.Next)
	}
	num := s.Next
	if num > maxNumber {
		return at, nil, HardState{}, errors.New("no number is left for a master")
	}
	at = Position{Epoch: (at.Epoch/epochSlots+1<<32)*epochSlots + uint64(num), Index: at.Index + 1<<32}
	s.Cluster = newCluster(at.Epoch)
	// No list of masters founded it, so it can't be taken for one that a list did.
	s.Founders = s.Cluster
	s.Next, s.Members = num+1, []Member{{num, id, addr}}
	return at, s.encode(), HardState{Promised: at.Epoch, Disk: newDisk(), Number: num, Numbered: true, Settled: at.Index}, nil
}

// outdated says whether this master is of a cluster that the given one replaced,
// and has it act on that. mu is held.
func (n *Node) outdated(cluster, from string) bool {
	k := n.known()
	if len(k) == 0 || n.failed != nil || !Replaces(cluster, k[0].Set.Cluster) {
		return false
	}
	if n.began() {
		n.forget(from) // it has nothing yet, and may be added to that one
		return true
	}
	n.failed = errors.New("the cluster was started again with only one of its masters or from a copy of its metadata, and the data here is from before that")
	n.log.Error("this master no longer takes part. To have it join, stop it and move its data away", "why", n.failed)
	n.stepDownLocked("replaced")
	return true
}

// Finish applies the whole log to a state, also what isn't known to be committed.
// For a master that goes on without the others: what they acknowledged together
// with it is in its log, but it may not have been told yet that it counts.
func Finish(s Storage, st StateMachine) error {
	at := st.Applied()
	if e, ok := s.EpochAt(at.Index); !ok && at.Index < s.Base().Index {
		return fmt.Errorf("the state is at %v but the log starts after %v", at, s.Base())
	} else if !ok || e != at.Epoch {
		return nil // the state was copied from another master, and is newer: see New
	}
	for i := at.Index + 1; i <= s.Last().Index; {
		entries, err := s.Read(i, 1<<20)
		if err != nil {
			return err
		}
		if len(entries) == 0 || entries[0].Index != i {
			return fmt.Errorf("entry %d is missing from the log", i)
		}
		if _, err := st.Apply(entries); err != nil {
			return fmt.Errorf("applying entry %d: %w", i, err)
		}
		i += uint64(len(entries))
	}
	return nil
}

// MembersOf returns the masters in a set as a state has it, or if there is none
// yet, those that the master with this hard state began the cluster with.
func MembersOf(set []byte, hs HardState) ([]Member, error) {
	if len(set) == 0 {
		if hs.Founding == "" {
			return nil, nil
		}
		set = []byte(hs.Founding)
	}
	s, err := decodeSet(set)
	return s.Members, err
}
