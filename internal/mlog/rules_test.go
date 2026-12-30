package mlog

import (
	"context"
	"testing"
	"time"
)

// These are the rules whose breaking the simulation is unlikely to notice.

func testNode(t *testing.T, id string, disk *memStorage, members ...string) *Node {
	n, err := New(Config{ID: id, Members: members, Storage: disk,
		State: &memState{ids: map[string]bool{}, orac: &oracle{entries: map[uint64]Entry{}}}})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// An entry of an earlier epoch isn't committed by being on a majority: another
// master with a later one in its place could still win (Raft paper, figure 8).
func TestEarlierEpochIsNotCommittedByCopies(t *testing.T) {
	d := newMemStorage()
	d.SaveHard(HardState{Promised: 64})
	d.Append([]Entry{{Index: 1, Epoch: 64, Data: []byte("a")}, {Index: 2, Epoch: 64, Data: []byte("b")}})
	n := testNode(t, "m1", d, "m1", "m2", "m3")
	n.mode = modeTaking
	tm := &term{epoch: 192, match: map[string]uint64{"m2": 2}, heard: map[string]time.Time{}, kick: map[string]chan struct{}{}}
	tm.ctx, tm.cancel = context.WithCancel(context.Background())
	defer tm.cancel()
	n.term = tm
	n.advanceLocked(tm)
	if n.commit != 0 {
		t.Fatalf("committed %d by copies of an earlier epoch", n.commit)
	}
	d.Append([]Entry{{Index: 3, Epoch: 192}})
	n.advanceLocked(tm)
	if n.commit != 0 {
		t.Fatalf("committed %d although only this master has entry 3", n.commit)
	}
	tm.match["m2"] = 3
	n.advanceLocked(tm)
	if n.commit != 3 {
		t.Fatalf("commit is %d, want 3", n.commit)
	}
}

// A recovering master that finds another recovering asks everybody again: the
// third may have acknowledged something between the two answers.
func TestRecoveringAsksAgainAfterFindingAnother(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3", "m4", "m5")
	at := func(i uint64) Witness { return Witness{Promised: 64, Last: Position{64, i}} }
	answers := func(i uint64, m2 bool) map[string]*AskResp {
		a := map[string]*AskResp{}
		for _, m := range []string{"m3", "m4", "m5"} {
			a[m] = &AskResp{Self: at(i), Ready: true}
		}
		a["m2"] = &AskResp{Self: at(i), Ready: !m2, Recovering: m2}
		return a
	}
	starting := answers(5, false)
	starting["m2"].Ready = false
	missing := answers(5, false)
	delete(missing, "m3")
	for round, a := range []map[string]*AskResp{missing, starting, answers(5, true), answers(9, true)} {
		done, err := n.joinLocked(a)
		if err != nil || done != (round == 3) {
			t.Fatalf("round %d: done %v, %v", round, done, err)
		}
	}
	if n.target == nil || n.target.Index != 9 {
		t.Fatalf("target is %v, want 9", n.target)
	}
}

// With more masters forgetful than may fail, none can tell what was lost.
func TestTooManyForgetful(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	for range 5 {
		done, _ := n.joinLocked(map[string]*AskResp{
			"m2": {Recovering: true}, "m3": {Ready: true, Self: Witness{64, Position{64, 9}}}})
		if done {
			t.Fatal("recovered from one master out of three")
		}
	}
}

func TestForeignEpochRefused(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	n.mode = modeFollowing
	if _, err := n.HandlePrepare(&PrepareReq{From: "m3", Epoch: 64 + 1}); err == nil {
		t.Fatal("took m2's epoch from m3")
	}
}

// fakeNet promises, then no longer knows of it.
type fakeNet struct {
	Transport
	appended bool
}

func (f *fakeNet) Prepare(_ context.Context, _ string, r *PrepareReq) (*PrepareResp, error) {
	return &PrepareResp{OK: true, Promised: r.Epoch}, nil
}
func (f *fakeNet) Confirm(context.Context, string, *ConfirmReq) (*ConfirmResp, error) {
	return &ConfirmResp{}, nil
}
func (f *fakeNet) Append(_ context.Context, _ string, r *AppendReq) (*AppendResp, error) {
	f.appended = true
	return &AppendResp{OK: true, Promised: r.Epoch, Votes: true, Match: r.Prev.Index + uint64(len(r.Entries))}, nil
}

// A promise by a master that lost its disk before all promises were in doesn't
// count: it may since have joined another epoch.
func TestPromiseForgottenBeforeTakingOver(t *testing.T) {
	d := newMemStorage()
	d.SaveHard(HardState{Promised: 64})
	n := testNode(t, "m1", d, "m1", "m2", "m3")
	f := &fakeNet{}
	n.cfg.Transport, n.mode = f, modeFollowing
	n.spawn(n.applyLoop)
	defer n.Stop()
	if err := n.Activate(context.Background()); err == nil || f.appended || d.Last().Index != 0 {
		t.Fatalf("took over by a promise that no longer stood: %v", err)
	}
}

// A recovering master needs every other master's answer. The one that is left
// out may be the only one that knows what this one acknowledged and forgot.
func TestRecoveringNeedsEveryAnswer(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	if n.mode != modeRecovering {
		t.Fatal("mode", n.mode)
	}
	m2 := &AskResp{Self: Witness{Promised: 64, Last: Position{64, 5}}, Ready: true}
	m3 := &AskResp{Self: Witness{Promised: 128, Last: Position{64, 9}}, Ready: true}
	for range 3 { // the second round settles it, when all answer
		if _, err := n.joinLocked(map[string]*AskResp{"m2": m2}); err != nil || n.target != nil {
			t.Fatalf("went by one answer of two: %v, %v", n.target, err)
		}
	}
	for range 3 {
		if _, err := n.joinLocked(map[string]*AskResp{"m2": m2, "m3": m3}); err != nil {
			t.Fatal(err)
		}
	}
	if n.target == nil || n.target.Index != 9 || n.promised.Load() != 128 {
		t.Fatalf("target %v, promised %d", n.target, n.promised.Load())
	}
}

// A new master joins a rescued one, which has nothing but what it began with.
// Until it has that too, it may only help a master that does.
func TestJoinRescued(t *testing.T) {
	at := Position{Epoch: 64 << 32, Index: 5000}
	m1 := &AskResp{Self: Witness{Promised: at.Epoch, Last: at}, History: "b", Founded: true}
	empty := &AskResp{Recovering: true, New: true}
	join := func(m1, m3 *AskResp) *Node {
		n := testNode(t, "m2", newMemStorage(), "m1", "m2", "m3")
		for range 4 {
			if _, err := n.joinLocked(map[string]*AskResp{"m1": m1, "m3": m3}); err != nil {
				t.Fatal(err)
			}
		}
		return n
	}
	n := join(m1, empty)
	if h, _ := n.History(); n.target == nil || h != "b" || n.Ready() {
		t.Fatalf("target %v, history %q, ready %v", n.target, h, n.Ready())
	}
	if r, _ := n.HandlePrepare(&PrepareReq{From: "m3", Epoch: 65<<32 + 2}); r.OK {
		t.Fatal("promised an empty master")
	}
	if r, _ := n.HandlePrepare(&PrepareReq{From: "m1", Epoch: 65 << 32, Last: at}); !r.OK {
		t.Fatal("didn't promise the rescued one")
	}
	// Once something was added, some master may have acknowledged and forgotten it.
	more := *m1
	more.Founded, more.Self.Last.Index = false, at.Index+1
	if n := join(&more, empty); n.target != nil {
		t.Fatal("joined with two masters forgetful")
	}
	if n := join(m1, &AskResp{Recovering: true, History: "b", Self: Witness{Last: more.Self.Last}}); n.target != nil {
		t.Fatal("joined although another has more than the first")
	}
	if n := join(m1, &AskResp{Ready: true, Self: Witness{Last: Position{64, 9}}}); n.target != nil {
		t.Fatal("joined masters of two histories")
	}
	if n := join(&AskResp{Recovering: true, History: "b"}, empty); n.Ready() {
		t.Fatal("made a new cluster of what is left of a rescued one")
	}
}

func TestOlderHistoryEnds(t *testing.T) {
	d := newMemStorage()
	d.SaveHard(HardState{Promised: 64})
	n := testNode(t, "m1", d, "m1", "m2", "m3")
	n.mode = modeFollowing
	if _, err := n.Meet("", false); err != nil || !n.Ready() {
		t.Fatal("refused a new master", err)
	}
	if _, err := n.Meet("b", true); err == nil || n.Ready() {
		t.Fatal("an old master goes on although the cluster was rescued")
	}
	d.history = "b"
	n, _ = New(Config{ID: "m1", Members: []string{"m1", "m2"}, Storage: d, History: "b", State: &memState{}})
	n.mode = modeFollowing
	if ours, err := n.Meet("", true); err == nil || ours != "b" || !n.Ready() {
		t.Fatalf("answered an old master, or stopped for one: %q %v", ours, err)
	}
}

// The first master of a history says that it only has the beginning until it has
// more, whether that was committed or not.
func TestRescuedClaimEnds(t *testing.T) {
	at := Position{Epoch: 64 << 32, Index: 5000}
	d := newMemStorage()
	d.SaveHard(HardState{Promised: at.Epoch})
	d.Reset(at)
	n, err := New(Config{ID: "m1", Members: []string{"m1", "m2", "m3"}, Storage: d, History: "b", Founded: at,
		State: &memState{at: at, ids: map[string]bool{}}})
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := n.HandleAsk(&AskReq{From: "m2"}); !r.Founded || r.New || r.History != "b" {
		t.Fatalf("%+v", r)
	}
	d.Append([]Entry{{Index: at.Index + 1, Epoch: at.Epoch + 64}})
	if r, _ := n.HandleAsk(&AskReq{From: "m2"}); r.Founded {
		t.Fatal("still says so after it was active")
	}
}
