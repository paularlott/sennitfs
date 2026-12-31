package mlog

import (
	"errors"
	"testing"
	"time"
)

// What counts is how much room a majority has. Who doesn't answer isn't full.
func TestRoomOfAMajority(t *testing.T) {
	disk := newMemStorage()
	n := testNode(t, "m1", disk, "m1", "m2", "m3")
	inCluster(t, n, e1)
	disk.fill(true)
	if n.Room() != None {
		t.Fatal("not active, it goes by its own disk")
	}
	disk.fill(false) // Little
	tm := testTerm(n, e1)
	var peers []*peer
	for _, p := range tm.peers {
		peers = append(peers, p)
	}
	if len(peers) != 2 {
		t.Fatal(peers)
	}
	set := func(a, b Room, heard time.Time) {
		peers[0].room, peers[1].room = a, b
		peers[0].heard, peers[1].heard = heard, heard
	}
	for _, x := range []struct {
		a, b Room
		want Room
	}{{Enough, Enough, Enough}, {Enough, None, Little}, {None, None, None}, {Little, None, Little}} {
		set(x.a, x.b, time.Now())
		if got := n.Room(); got != x.want {
			t.Errorf("with %v and %v it is %v, not %v", x.a, x.b, got, x.want)
		}
	}
	set(None, None, time.Now().Add(-time.Hour))
	if n.Room() != Enough {
		t.Error("the others are away, which isn't about room")
	}
}

// A disk that is full for a while ends nobody's part: a follower says so and
// keeps what it has, and the active one steps down.
func TestNoRoomIsNoFailure(t *testing.T) {
	disk := newMemStorage()
	n := testNode(t, "m1", disk, "m1", "m2", "m3")
	inCluster(t, n, e1)
	add := func(i uint64) *AppendResp {
		prev := Position{}
		if i > 1 {
			prev = Position{Epoch: e1 + 1, Index: i - 1}
		}
		r, err := n.HandleAppend(&AppendReq{Head: headFrom(n, 1, 0, e1+1), Prev: prev, Entries: []Entry{{Index: i, Epoch: e1 + 1}}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := add(1); !r.OK || r.Room != Little {
		t.Fatalf("%+v", r)
	}
	disk.fill(true)
	if r := add(2); r.OK || !r.NoRoom || r.Room != None {
		t.Fatalf("%+v", r)
	}
	n.mu.Lock()
	err := n.canLead()
	n.mu.Unlock()
	if n.Failed() != nil || !errors.Is(err, ErrNoRoom) {
		t.Fatal("failed:", n.Failed(), "can lead:", err)
	}
	disk.fill(false)
	if r := add(2); !r.OK || r.Match != 2 {
		t.Fatalf("%+v", r)
	}
}
