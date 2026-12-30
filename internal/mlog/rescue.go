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
	n.failed = errors.New("the cluster was rescued from a copy of its metadata, and this master's data is from before that")
	n.log.Error("this master no longer takes part. To have it join, stop it and move its data away", "why", n.failed)
	n.stepDownLocked("replaced")
	return true
}
