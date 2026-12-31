package mlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// These are the rules whose breaking the simulation is unlikely to notice.

func masters(ids ...string) (l []Member) {
	for _, id := range ids {
		l = append(l, Member{ID: id, Addr: id})
	}
	return l
}

// nobody is a network without anybody else.
type nobody struct{ Transport }

func (nobody) Append(context.Context, Member, *AppendReq) (*AppendResp, error) {
	return nil, errors.New("no answer")
}

func bareNode(t *testing.T, id string, disk *memStorage, ids ...string) *Node {
	n, err := New(Config{ID: id, Addr: id, Founders: masters(ids...), Storage: disk, Transport: nobody{},
		State: &memState{ids: map[string]bool{}, orac: &oracle{entries: map[uint64]Entry{}}}})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// testNode is one that was around for long enough to have heard of all.
func testNode(t *testing.T, id string, disk *memStorage, ids ...string) *Node {
	n := bareNode(t, id, disk, ids...)
	n.begun = time.Time{}
	return n
}

// inCluster has a node take part, as one of those who began the cluster.
func inCluster(t *testing.T, n *Node, promised uint64) {
	m, _ := n.founding.named(n.cfg.ID)
	hs := n.hs
	hs.Number, hs.Numbered, hs.Promised = m.Number, true, promised
	if err := n.join(hs, Sets{{Set: n.founding}}); err != nil {
		t.Fatal(err)
	}
}

func testTerm(n *Node, epoch uint64) *term {
	tm := &term{epoch: epoch, peers: map[uint32]*peer{}}
	tm.ctx, tm.cancel = context.WithCancel(context.Background())
	n.term, n.mode = tm, modeTaking
	n.meet(tm)
	return tm
}

func headFrom(n *Node, from, to uint32, epoch uint64) Head {
	m, _ := n.founding.number(from)
	return Head{From: m, To: to, Founders: n.founding.Founders, Epoch: epoch}
}

const e1 = epochSlots // of the first master

// An entry of an earlier epoch isn't committed by being on a majority: another
// master with a later one in its place could still win (Raft paper, figure 8).
func TestEarlierEpochIsNotCommittedByCopies(t *testing.T) {
	d := newMemStorage()
	n := testNode(t, "m1", d, "m1", "m2", "m3")
	inCluster(t, n, e1)
	d.Append([]Entry{{Index: 1, Epoch: e1, Data: []byte("a")}, {Index: 2, Epoch: e1, Data: []byte("b")}})
	tm := testTerm(n, 3*e1)
	defer tm.cancel()
	tm.peers[1].match = 2
	n.advanceLocked(tm)
	if n.commit != 0 {
		t.Fatalf("committed %d by copies of an earlier epoch", n.commit)
	}
	d.Append([]Entry{{Index: 3, Epoch: 3 * e1}})
	n.advanceLocked(tm)
	if n.commit != 0 {
		t.Fatalf("committed %d although only this master has entry 3", n.commit)
	}
	tm.peers[1].match = 3
	n.advanceLocked(tm)
	if n.commit != 3 {
		t.Fatalf("commit is %d, want 3", n.commit)
	}
}

func said(id string, r AskResp) answer {
	r.ID = id
	return answer{Member{ID: id, Addr: id}, &r}
}

// A recovering master that finds another recovering asks everybody again: the
// third may have acknowledged something between the two answers.
func TestRecoveringAsksAgainAfterFindingAnother(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3", "m4", "m5")
	at := func(i uint64) Witness { return Witness{Promised: e1, Last: Position{e1, i}} }
	answers := func(i uint64, m2 bool) (a []answer) {
		for _, m := range []string{"m3", "m4", "m5"} {
			a = append(a, said(m, AskResp{Self: at(i), Ready: true}))
		}
		return append(a, said("m2", AskResp{Self: at(i), Ready: !m2, Recovering: m2}))
	}
	starting := answers(5, false)
	starting[3].Ready = false
	missing := answers(5, false)[1:]
	for round, a := range [][]answer{missing, starting, answers(5, true), answers(9, true)} {
		done, err := n.joinLocked(a)
		if err != nil || done != (round == 3) {
			t.Fatalf("round %d: done %v, %v", round, done, err)
		}
	}
	if n.target == nil || n.target.Index != 9 {
		t.Fatalf("target is %v, want 9", n.target)
	}
}

// With a majority forgetful, none can tell what was lost.
func TestTooManyForgetful(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	for range 5 {
		done, _ := n.joinLocked([]answer{
			said("m2", AskResp{Recovering: true}), said("m3", AskResp{Ready: true, Self: Witness{e1, Position{e1, 9}}})})
		if done {
			t.Fatal("recovered from one master out of three")
		}
	}
}

func TestForeignEpochRefused(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	inCluster(t, n, 0)
	if _, err := n.HandlePrepare(&PrepareReq{Head: headFrom(n, 2, 0, e1+2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.HandlePrepare(&PrepareReq{Head: headFrom(n, 2, 0, 2*e1+1)}); err == nil {
		t.Fatal("took m2's epoch from m3")
	}
}

// Masters that were configured with different lists have nothing to do with
// each other, nor have those of different clusters.
func TestOtherClusterRefused(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	inCluster(t, n, 0)
	for _, l := range [][]Member{masters("m1", "m3", "m2"), masters("m1", "m2", "m3", "m4"), masters("m1")} {
		h := headFrom(n, 1, 0, e1+1)
		h.Founders = Found(l).Founders
		if _, err := n.HandleAppend(&AppendReq{Head: h}); err == nil {
			t.Fatalf("listened to one configured with %v", l)
		}
	}
	n.sets[0].Set.Cluster = "one"
	h := headFrom(n, 1, 0, e1+1)
	h.Cluster = "two"
	if _, err := n.HandleAppend(&AppendReq{Head: h}); err == nil {
		t.Fatal("listened to one of another cluster")
	}
	h.Cluster = "one"
	if _, err := n.HandleAppend(&AppendReq{Head: h}); err != nil {
		t.Fatal(err)
	}
}

// fakeNet promises, then no longer knows of it.
type fakeNet struct {
	Transport
	appended bool
}

func (f *fakeNet) Prepare(_ context.Context, _ Member, r *PrepareReq) (*PrepareResp, error) {
	return &PrepareResp{OK: true, Promised: r.Epoch}, nil
}
func (f *fakeNet) Confirm(context.Context, Member, *ConfirmReq) (*ConfirmResp, error) {
	return &ConfirmResp{}, nil
}
func (f *fakeNet) Append(_ context.Context, _ Member, r *AppendReq) (*AppendResp, error) {
	f.appended = true
	return &AppendResp{OK: true, Promised: r.Epoch, Votes: true, Match: r.Prev.Index + uint64(len(r.Entries))}, nil
}

// A promise by a master that lost its disk before all promises were in doesn't
// count: it may since have joined another epoch.
func TestPromiseForgottenBeforeTakingOver(t *testing.T) {
	d := newMemStorage()
	n := testNode(t, "m1", d, "m1", "m2", "m3")
	inCluster(t, n, e1)
	f := &fakeNet{}
	n.cfg.Transport = f
	n.spawn(n.applyLoop)
	defer n.Stop()
	if err := n.Activate(context.Background()); err == nil || f.appended || d.Last().Index != 0 {
		t.Fatalf("took over by a promise that no longer stood: %v", err)
	}
}

// oneAnswers is a network where only m2 does, and has more in its log.
type oneAnswers struct {
	fakeNet
	has Entry
}

func (f *oneAnswers) Prepare(_ context.Context, m Member, r *PrepareReq) (*PrepareResp, error) {
	if m.ID != "m2" {
		return nil, errors.New("no answer")
	}
	return &PrepareResp{OK: true, Promised: r.Epoch, Last: f.has.pos()}, nil
}
func (f *oneAnswers) Confirm(_ context.Context, _ Member, r *ConfirmReq) (*ConfirmResp, error) {
	return &ConfirmResp{OK: true, Promised: r.Epoch}, nil
}
func (f *oneAnswers) Fetch(_ context.Context, _ Member, r *FetchReq) (*FetchResp, error) {
	return &FetchResp{OK: true, Promised: r.Epoch, Entries: []Entry{f.has}}, nil
}

// The log copied when taking over may say that there are more masters than were
// asked. Those that promised have to be a majority of these too: the others may
// have gone on without them.
func TestPromisesOfTheNewestSet(t *testing.T) {
	d := newMemStorage()
	n := testNode(t, "m1", d, "m1", "m2", "m3")
	inCluster(t, n, e1+1) // so that its own epoch is a later one than that of the log
	f := &oneAnswers{has: logged(1, e1+1, with(n.founding, "c", "m4"))}
	n.cfg.Transport = f
	n.spawn(n.applyLoop)
	defer n.Stop()
	if err := n.Activate(context.Background()); err == nil || f.appended || d.Last() != f.has.pos() {
		t.Fatalf("took over by the promises of two of four: %v, log ends at %v", err, d.Last())
	}
}

// What a master wrote and nobody else got is gone when its disk is. Others still
// remember that it had it, but once it has recovered that doesn't make its data
// old: it would count as one that has forgotten again.
func TestRecoveredIsNotOld(t *testing.T) {
	d := newMemStorage()
	n := testNode(t, "m1", d, "m1", "m2", "m3")
	had := Witness{Promised: e1, Last: Position{e1, 9}}
	say := func(num uint32, had Witness) answer {
		return said(fmt.Sprintf("m%d", num+1), AskResp{Numbered: true, Number: num, Self: Witness{Promised: e1}, Ready: true, Known: true, You: had, Founders: Found(masters("m1", "m2", "m3")).Founders})
	}
	n.begun = time.Time{}
	for range 3 {
		n.joinLocked([]answer{say(1, had), say(2, had)})
	}
	if n.mode != modeFollowing {
		t.Fatal("didn't recover:", n.mode)
	}
	again := func(had Witness) mode {
		n := bareNode(t, "m1", d.copy(), "m1", "m2", "m3")
		n.joinLocked([]answer{say(1, had)})
		return n.mode
	}
	if m := again(had); m != modeFollowing {
		t.Fatal("after a restart:", m)
	}
	had.Last.Index++
	if m := again(had); m != modeRecovering {
		t.Fatal("with more than was gone:", m)
	}
}

// A number may be of a set that was undone, and its master offered another since.
// It is there all the same, as one that has forgotten what it did by the first.
func TestOfferedAnotherNumber(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	s := with(n.founding, "c", "m4")
	at := Witness{Promised: e1, Last: Position{e1, 9}}
	say := func(num uint32, id uint32) answer {
		return said(fmt.Sprintf("m%d", id), AskResp{Self: at, Ready: id < 4, Waiting: id == 4, Numbered: true, Number: num,
			Sets: Sets{{Position{e1, 1}, with(n.founding, "c")}, {Position{e1, 9}, s}}})
	}
	for i := range 3 {
		n.joinLocked([]answer{say(1, 2), say(2, 3), say(4, 4)})
		if i == 0 && n.target != nil {
			t.Fatal("went on in the round in which it found out")
		}
	}
	if n.target == nil {
		t.Fatal("waits for a number that nobody has")
	}
}

// One that began a cluster in which nothing is written yet has lost nothing when
// it is restarted, although it is as empty as a new disk.
func TestEmptyIsNotLost(t *testing.T) {
	d := newMemStorage()
	n := testNode(t, "m1", d, "m1", "m2", "m3")
	say := func(num uint32, ready bool) answer {
		return said(fmt.Sprintf("m%d", num+1), AskResp{Ready: ready, Recovering: !ready, Numbered: ready, Number: num, Founders: n.founding.Founders})
	}
	n.begun = time.Time{}
	for range 3 {
		n.joinLocked([]answer{say(1, true), say(2, true)})
	}
	if n.mode != modeFollowing {
		t.Fatal("didn't begin:", n.mode)
	}
	n = bareNode(t, "m1", d.copy(), "m1", "m2", "m3")
	if n.joinLocked([]answer{say(1, true), say(2, false)}); n.mode != modeFollowing {
		t.Fatal("after a restart, with another's disk lost:", n.mode)
	}
}

// After a power cut everywhere the masters get what they lack from whoever has
// it, and all are ready, although none is active and none is told to be. The
// election begins only when a majority is ready.
func TestReadyWithoutAnActiveOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &world{t: t, rng: rand.New(rand.NewPCG(1, 1)), nodes: map[string]*simNode{}, intents: map[string]bool{}, cut: map[[2]string]bool{},
			orac: &oracle{entries: map[uint64]Entry{}}, stats: map[string]int{}, log: slog.New(slog.DiscardHandler), members: []string{"m1", "m2", "m3"}}
		for _, id := range w.members {
			w.nodes[id] = &simNode{addr: id, list: masters(w.members...), disk: newMemStorage(), state: &memState{ids: map[string]bool{}, orac: w.orac}}
			w.start(id)
		}
		time.Sleep(4 * time.Second)
		n := w.nodes["m1"].n
		if err := n.Activate(t.Context()); err != nil {
			t.Fatal(err)
		}
		for i := range 50 {
			if _, err := n.Propose(t.Context(), fmt.Append(nil, i)); err != nil {
				t.Fatal(err)
			}
			if i == 25 {
				for _, id := range w.members {
					w.nodes[id].disk.flush()
				}
			}
		}
		w.nodes["m2"].disk.flush() // the only one with all
		for _, id := range w.members {
			w.crash(id)
			sn := w.nodes[id]
			sn.disk, sn.state = sn.disk.powerCut(func(int) int { return 1 }), sn.state.powerCut()
		}
		if w.nodes["m1"].disk.Last() == w.nodes["m2"].disk.Last() {
			t.Fatal("nothing was lost")
		}
		for _, id := range w.members {
			w.start(id)
		}
		time.Sleep(5 * time.Second)
		for _, id := range w.members {
			if s := w.nodes[id].n.Status(); s.Mode != "following" || s.Last != w.nodes["m2"].disk.Last() {
				t.Errorf("%+v", s)
			}
			w.nodes[id].n.Stop()
		}
		time.Sleep(time.Minute)
	})
}

// One that was a master before and is to be added again asks the others whether
// it was, also if it had long stopped asking.
func TestAsksWhetherItWasAdded(t *testing.T) {
	n := testNode(t, "m4", newMemStorage(), "m1", "m2", "m3")
	n.hs.Recovering, n.mode = false, modeFollowing
	h := Head{From: Member{0, "m1", "m1"}, To: 3, Cluster: "c", Epoch: e1}
	if _, err := n.HandleAppend(&AppendReq{Head: h, Learner: n.life}); err != nil || n.mode != modeOutside {
		t.Fatal(err, n.mode)
	}
	if len(n.rejoin) == 0 {
		t.Fatal("waits to be told")
	}
}

// A change is done when a majority knows it. Else the only one that does could
// lose its disk, and the others would wait for the master that was removed.
func TestChangeIsDoneWhenOthersKnow(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	inCluster(t, n, 0)
	f := &willing{}
	n.cfg.Transport = f
	n.spawn(n.applyLoop)
	defer n.Stop()
	if err := n.Activate(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.slow.Store(n.cfg.Storage.Last().Index + 1)
	if err := n.RemoveMaster(context.Background(), "m3"); err != nil {
		t.Fatal(err)
	}
	if at := n.known()[0].At.Index; f.told.Load() < at {
		t.Fatalf("done at %d, and the other one was only told of %d", at, f.told.Load())
	}
}

// willing agrees to everything, and notes how far m2 was told that the log is
// committed. It takes its time over hearing of slow, if that isn't 0.
type willing struct {
	Transport
	told, slow atomic.Uint64
}

func (f *willing) Prepare(_ context.Context, _ Member, r *PrepareReq) (*PrepareResp, error) {
	return &PrepareResp{OK: true, Promised: r.Epoch}, nil
}
func (f *willing) Confirm(_ context.Context, _ Member, r *ConfirmReq) (*ConfirmResp, error) {
	return &ConfirmResp{OK: true, Promised: r.Epoch}, nil
}
func (f *willing) Append(_ context.Context, m Member, r *AppendReq) (*AppendResp, error) {
	if m.ID == "m2" {
		if at := f.slow.Load(); at > 0 && r.Commit >= at {
			time.Sleep(100 * time.Millisecond)
		}
		f.told.Store(max(f.told.Load(), r.Commit))
	}
	return &AppendResp{OK: true, Promised: r.Epoch, Votes: true, Match: r.Prev.Index + uint64(len(r.Entries))}, nil
}

// A master that comes back with another list than the one the cluster just began
// with goes by the cluster's. By its own it would never be let in.
func TestBeginsWithTheOthersList(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m2", "m3", "m1")
	theirs := Found(masters("m1", "m2", "m3"))
	at := Witness{Promised: e1, Last: Position{e1, 1}}
	sets := Sets{{Set: theirs}, {Position{e1, 1}, with(theirs, "c")}}
	m2 := said("m2", AskResp{Self: at, Ready: true, Numbered: true, Number: 1, Sets: sets, Founders: theirs.Founders})
	m3 := said("m3", AskResp{Self: at, Ready: true, Numbered: true, Number: 2, Sets: sets, Founders: theirs.Founders})
	for range 3 {
		n.joinLocked([]answer{m2, m3})
	}
	if k := n.known(); n.target == nil || k[0].Set.Founders != theirs.Founders || n.hs.Number != 0 {
		t.Fatalf("%+v, number %d", k, n.hs.Number)
	}
}

// A recovering master needs every other master's answer. The one that is left
// out may be the only one that knows what this one acknowledged and forgot.
func TestRecoveringNeedsEveryAnswer(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	if n.mode != modeRecovering {
		t.Fatal("mode", n.mode)
	}
	m2 := said("m2", AskResp{Self: Witness{Promised: e1, Last: Position{e1, 5}}, Ready: true})
	m3 := said("m3", AskResp{Self: Witness{Promised: 2 * e1, Last: Position{e1, 9}}, Ready: true})
	for range 3 { // the second round settles it, when all answer
		if _, err := n.joinLocked([]answer{m2}); err != nil || n.target != nil {
			t.Fatalf("went by one answer of two: %v, %v", n.target, err)
		}
	}
	for range 3 {
		if _, err := n.joinLocked([]answer{m2, m3}); err != nil {
			t.Fatal(err)
		}
	}
	if n.target == nil || n.target.Index != 9 || n.promised.Load() != 2*e1 {
		t.Fatalf("target %v, promised %d", n.target, n.promised.Load())
	}
}

// ---- changing the masters

// with is a set with members added to that of a node, by number.
func with(s Set, cluster string, ids ...string) Set {
	s.Cluster = cluster
	s.Members = append([]Member{}, s.Members...)
	for _, id := range ids {
		s.Members = append(s.Members, Member{Number: s.Next, ID: id, Addr: id})
		s.Next++
	}
	return s
}

func logged(i, epoch uint64, s Set) Entry {
	return Entry{Index: i, Epoch: epoch, Set: true, Data: s.encode()}
}

// The masters aren't changed before an entry of this epoch is committed, nor
// twice at a time.
func TestOneChangeAtATime(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	inCluster(t, n, e1)
	tm := testTerm(n, 2*e1)
	defer tm.cancel()
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.write([]Entry{{Index: 1, Epoch: 2 * e1}}); err != nil {
		t.Fatal(err)
	}
	tm.start = 1
	s := with(n.founding, "c", "m4", "m5")
	if _, err := n.change(tm, s.Members[:4], 4); err == nil {
		t.Fatal("changed before anything of this epoch was committed")
	}
	tm.peers[1].match = 1
	n.advanceLocked(tm)
	if _, err := n.change(tm, s.Members[:4], 4); err != nil {
		t.Fatal(err)
	}
	if _, err := n.change(tm, s.Members, 5); err == nil {
		t.Fatal("changed again before that was committed")
	}
	// It takes three of the four, and two of the three before.
	tm.peers[1].match = 2
	n.advanceLocked(tm)
	if n.commit != 1 {
		t.Fatal("committed by two of four")
	}
	tm.peers[3].match = 2
	n.advanceLocked(tm)
	if n.commit != 2 || len(n.known()) != 1 {
		t.Fatalf("commit is %d, sets %v", n.commit, n.known())
	}
	if _, err := n.change(tm, s.Members, 5); err != nil {
		t.Fatal(err)
	}
}

// A new set is only committed once a majority of the one before has it, or one
// that lost its disk couldn't find out about it: with two masters, the one
// making the change and the new one would do otherwise.
func TestBothSetsCount(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2")
	inCluster(t, n, e1)
	tm := testTerm(n, e1)
	defer tm.cancel()
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.write([]Entry{logged(1, e1, with(n.founding, "c", "m3"))}); err != nil {
		t.Fatal(err)
	}
	n.meet(tm)
	tm.peers[2].match = 1
	n.advanceLocked(tm)
	if n.commit != 0 {
		t.Fatal("committed without m2")
	}
	tm.peers[1].match = 1
	n.advanceLocked(tm)
	if n.commit != 1 {
		t.Fatal("not committed with all three")
	}
}

// One that is just being added can't become active: a master that lost its disk
// asks only those that others know of.
func TestNewMasterCantLeadYet(t *testing.T) {
	n := testNode(t, "m3", newMemStorage(), "m1", "m2")
	n.mu.Lock()
	defer n.mu.Unlock()
	first := Found(masters("m1", "m2"))
	hs := n.hs
	hs.Number, hs.Numbered = 2, true
	if err := n.join(hs, Sets{{Set: first}}); err != nil {
		t.Fatal(err)
	}
	if err := n.write([]Entry{logged(1, e1, with(first, "c", "m3"))}); err != nil {
		t.Fatal(err)
	}
	if n.canLead() == nil {
		t.Fatal("could lead before it was certain to be added")
	}
	n.commitLocked(1)
	if err := n.canLead(); err != nil {
		t.Fatal(err)
	}
}

// One that is no longer in the cluster gets no promise.
func TestRemovedGetsNoPromise(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	inCluster(t, n, e1)
	s := with(n.founding, "c")
	s.Members = s.Members[:2]
	n.mu.Lock()
	if err := n.write([]Entry{logged(1, e1, s)}); err != nil {
		t.Fatal(err)
	}
	n.commitLocked(1)
	n.mu.Unlock()
	h := headFrom(n, 2, 0, 5*e1+2)
	if r, err := n.HandlePrepare(&PrepareReq{Head: h, Last: Position{9 * e1, 99}}); err == nil {
		t.Fatalf("a removed master got %+v", r)
	}
	if n.promised.Load() != e1 {
		t.Fatal("and disturbed this one")
	}
	h = headFrom(n, 1, 0, 5*e1+1)
	h.From.Number, h.From.ID, h.Epoch = 7, "m7", 5*e1+7
	if r, err := n.HandlePrepare(&PrepareReq{Head: h}); err != nil || !r.OK {
		t.Fatalf("one that this master hasn't heard of yet got %+v, %v", r, err)
	}
}

// What is meant for the master that had this place before isn't taken.
func TestMeantForAnother(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
	inCluster(t, n, 0)
	if _, err := n.HandlePrepare(&PrepareReq{Head: headFrom(n, 1, 5, e1+1)}); err == nil {
		t.Fatal("promised as another")
	}
	if _, err := n.HandleConfirm(&ConfirmReq{headFrom(n, 1, 5, e1+1)}); err == nil {
		t.Fatal("confirmed as another")
	}
}

// Only the disk that an active master asked is made a new master's. A message
// that comes late, to one that lost its disk since, would have it take part
// although it has forgotten.
func TestLearnerIsTheDiskThatWasAsked(t *testing.T) {
	n := testNode(t, "m4", newMemStorage(), "m1", "m2", "m3")
	h := Head{From: Member{0, "m1", "m1"}, To: 3, Cluster: "c", Epoch: e1}
	if _, err := n.HandleAppend(&AppendReq{Head: h, Learner: n.life + 1}); err == nil || n.hs.Numbered {
		t.Fatal("took a number meant for another disk")
	}
	r, err := n.HandleAppend(&AppendReq{Head: h, Learner: n.life})
	if err != nil || r.Votes || n.hs.Number != 3 || n.hs.Recovering {
		t.Fatalf("%+v, %v, %+v", r, err, n.hs)
	}
	// It counts once the log has it among the masters, and others confirm that
	// they know of nothing it has forgotten.
	s := with(Found(masters("m1", "m2", "m3")), "c", "m4")
	r, err = n.HandleAppend(&AppendReq{Head: h, Entries: []Entry{logged(1, e1, s)}, Commit: 1})
	if err != nil || r.Votes || n.mode != modeStarting {
		t.Fatalf("%+v, %v, %v", r, err, n.mode)
	}
}

// A number offered to a master that then wasn't added can go to another one. The
// first doesn't take part by it.
func TestNumberGivenToAnother(t *testing.T) {
	n := testNode(t, "m4", newMemStorage(), "m1", "m2", "m3")
	h := Head{From: Member{0, "m1", "m1"}, To: 3, Cluster: "c", Epoch: e1}
	s := with(Found(masters("m1", "m2", "m3")), "c", "m5")
	_, err := n.HandleAppend(&AppendReq{Head: h, Learner: n.life, Entries: []Entry{logged(1, e1, s)}, Commit: 1})
	if err != nil || n.hs.Number != 3 || n.mode != modeOutside {
		t.Fatalf("%v, %+v, %v", err, n.hs, n.mode)
	}
}

// A master that lost its disk asks those in the newest set there is, and those
// in one that may yet be undone, whatever its configuration says.
func TestRecoveringAsksTheNewestSets(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2")
	s1 := with(n.founding, "c", "m3")
	s2 := with(s1, "c", "m4")
	at := Witness{Promised: 9 * e1, Last: Position{e1, 9}}
	sets := Sets{{Position{e1, 3}, s1}, {Position{e1, 9}, s2}}
	m2 := said("m2", AskResp{Self: at, Ready: true, Numbered: true, Number: 1, Sets: Sets{{Set: with(n.founding, "")}}})
	m3 := said("m3", AskResp{Self: at, Ready: true, Numbered: true, Number: 2, Sets: sets})
	m4 := said("m4", AskResp{Self: at, Waiting: true, Numbered: true, Number: 3})
	for range 3 {
		if n.joinLocked([]answer{m2, m3}); n.target != nil {
			t.Fatal("went on without m4")
		}
	}
	for range 2 {
		n.joinLocked([]answer{m2, m3, m4})
	}
	if n.target == nil {
		t.Fatal("didn't go on with all")
	}
}

// One that was the only master listens for others before it goes by its data:
// it may be a copy from then.
func TestListensBeforeGoingAlone(t *testing.T) {
	n := bareNode(t, "m1", newMemStorage(), "m1")
	for range 3 {
		if n.joinLocked(nil); n.mode != modeRecovering {
			t.Fatal("began a cluster at once")
		}
	}
	n.begun = time.Time{}
	for range 2 {
		n.joinLocked(nil)
	}
	if n.mode != modeFollowing {
		t.Fatal("didn't begin a cluster")
	}
	// Another knows it from before.
	h := Head{From: Member{3, "m4", "m4"}, Founders: n.founding.Founders, Cluster: newCluster(0), Epoch: e1 + 3}
	if _, err := n.HandlePrepare(&PrepareReq{Head: h}); err == nil || n.mode != modeRecovering || n.hs.Founding != "" {
		t.Fatalf("goes on with an empty disk: %v, %v", err, n.mode)
	}
}

// The same for one with data, from when it was the only master: others may have
// been added since.
func TestListensWithOldData(t *testing.T) {
	d := newMemStorage()
	n := testNode(t, "m1", d, "m1")
	inCluster(t, n, e1)
	n = bareNode(t, "m1", d.copy(), "m1")
	if n.joinLocked(nil); n.mode != modeStarting {
		t.Fatal("went on alone at once")
	}
	n.begun = time.Time{}
	if n.joinLocked(nil); n.mode != modeFollowing {
		t.Fatal("didn't go on alone")
	}
}

// Fewer than a majority may have forgotten in each set that may count, not only
// in the one that certainly did.
func TestTooManyForgetfulInALaterSet(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3", "m4")
	four := with(n.founding, "c")
	three := with(n.founding, "c")
	three.Members = three.Members[:3]
	at := Witness{Promised: e1, Last: Position{e1, 5}}
	try := func(sets Sets) bool {
		n.target, n.forgot = nil, nil
		say := func(num uint32, forgot bool) answer {
			return said(fmt.Sprintf("m%d", num+1), AskResp{Self: at, Ready: !forgot, Recovering: forgot, Numbered: true, Number: num, Sets: sets})
		}
		for range 3 {
			n.joinLocked([]answer{say(1, true), say(2, false), say(3, false)})
		}
		return n.target != nil
	}
	if try(Sets{{Position{e1, 1}, four}, {Position{e1, 5}, three}}) {
		t.Fatal("went on although two of three had forgotten")
	}
	if !try(Sets{{Position{e1, 1}, four}}) {
		t.Fatal("didn't go on with two of four")
	}
}

// What is certain about the masters is still so after a restart, although the
// state is written late: those before may be gone.
func TestSettledSetIsRemembered(t *testing.T) {
	d := newMemStorage()
	n := testNode(t, "m1", d, "m1", "m2")
	inCluster(t, n, e1)
	n.mu.Lock()
	n.write([]Entry{logged(1, e1, with(n.founding, "c", "m3"))})
	n.commitLocked(1)
	n.mu.Unlock()
	n = testNode(t, "m1", d.copy(), "m1", "m2")
	if s, ok := n.Masters(); !ok || len(s.Set.Members) != 3 || len(n.known()) != 1 {
		t.Fatalf("%+v %v", s, ok)
	}
}

// rescued is a master made from a copy of a state.
func rescued(t testing.TB, id string, at Position, set Set) (*memStorage, *memState) {
	d := newMemStorage()
	st := &memState{ids: map[string]bool{}, orac: &oracle{entries: map[uint64]Entry{}}}
	to, b, hs, err := Rescued(at, set.encode(), id, id)
	if err != nil {
		t.Fatal(err)
	}
	d.SaveHard(hs)
	d.Reset(to)
	x, _ := decodeSet(b)
	st.at, st.set = to, Stated{to, x}
	st.Sync()
	return d, st
}

// After a rescue there is one master, whatever the copy says of others. New ones
// that are configured with the old list wait to be added, and those of before
// stop for good, whoever of the two asks.
func TestRescued(t *testing.T) {
	was := with(Found(masters("m1", "m2", "m3")), newCluster(0), "m4")
	was.Next = 100
	d, st := rescued(t, "m1", Position{5*e1 + 2, 1000}, was)
	n, err := New(Config{ID: "m1", Addr: "m1", Founders: masters("m1", "m2", "m3"), Storage: d, State: st, Transport: nobody{}})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := n.Masters()
	if !ok || len(s.Set.Members) != 1 || s.Set.Members[0].Number < was.Next || !Replaces(s.Set.Cluster, was.Cluster) || !Replaces(s.Set.Cluster, "") {
		t.Fatalf("%+v", s)
	}
	n.begun = time.Time{}
	if n.joinLocked(nil); n.canLead() != nil {
		t.Fatal(n.canLead())
	}

	ask, _ := n.HandleAsk(&AskReq{From: Member{ID: "m2", Addr: "m2"}})
	fresh := testNode(t, "m2", newMemStorage(), "m1", "m2", "m3")
	for range 3 {
		fresh.joinLocked([]answer{{Member{ID: "m1", Addr: "m1"}, ask}})
	}
	if fresh.mode != modeOutside {
		t.Fatal("a new one took part without being added")
	}

	for _, cluster := range []string{was.Cluster, ""} { // "" as 0.1.0 has it
		for _, asks := range []bool{true, false} {
			old := testNode(t, "m2", newMemStorage(), "m1", "m2", "m3")
			inCluster(t, old, e1)
			old.mu.Lock()
			if cluster != "" {
				old.write([]Entry{logged(1, e1, with(old.founding, cluster))})
			} else {
				old.write([]Entry{{Index: 1, Epoch: e1}})
			}
			old.mu.Unlock()
			if asks {
				a, err := n.HandleAsk(old.askReq(true))
				if err != nil {
					t.Fatal("an old master isn't told:", err)
				}
				old.mu.Lock()
				old.outdated(a.Sets[0].Set.Cluster, "m1")
				old.mu.Unlock()
			} else if _, err := old.HandleAsk(n.askReq(false)); err == nil {
				t.Fatal("answered as if nothing was")
			}
			if old.Failed() == nil || old.Ready() || n.Failed() != nil {
				t.Fatal("an old master goes on, or the new one doesn't")
			}
			if _, err := n.HandlePrepare(&PrepareReq{Head: old.head(99 * e1), Last: Position{99 * e1, 99999}}); err == nil {
				t.Fatal("promised an old master")
			}
		}
	}
	// Clusters that aren't one after the other leave each other alone.
	_, other := rescued(t, "m1", Position{5*e1 + 2, 1000}, was)
	if n.outdated(other.set.Set.Cluster, "m1") || Replaces(newCluster(0), "") || Replaces(newCluster(0), newCluster(0)) {
		t.Fatal("stopped for a cluster that didn't replace its own")
	}
}

// A set that was never committed, in the old log of one that is no longer a
// master, doesn't count once another was proposed in a later epoch. With it a
// master that is in the newest one took itself for one removed, and waited for
// good, and the others for it.
func TestAbandonedSet(t *testing.T) {
	first := with(Found(masters("m1", "m2", "m4")), "c")
	old, now := with(first, "c", "m3"), with(first, "c", "m7", "m3")
	now.Members = append(now.Members[:3:3], now.Members[4]) // m3 again, by a later number
	certain := Stated{Position{e1, 226}, first}
	a, b := Stated{Position{e1, 240}, old}, Stated{Position{2 * e1, 251}, now}
	for _, l := range [][]Sets{{{certain, a}, {certain, b}}, {{certain, b}, {certain, a}}} {
		if s := relevant(236, l...); len(s) != 2 || s[1].At != b.At {
			t.Errorf("%v count", s)
		}
	}
	// Nothing says so of the sets that two may each have begun the log with.
	zero := Stated{Set: Found(masters("m1", "m2", "m4"))}
	if s := relevant(0, Sets{zero, {Position{e1, 1}, first}}, Sets{zero, {Position{2 * e1, 1}, first}}); len(s) != 3 {
		t.Errorf("only %v count", s)
	}

	// A log with a later epoch at its place shows it too, if whoever knew the end
	// of what was committed lost its disk.
	for _, c := range []struct {
		last Position
		sets Sets
		is   bool
	}{
		{Position{2 * e1, 240}, Sets{certain}, true},
		{Position{2 * e1, 239}, Sets{certain}, false}, // not that far
		{Position{e1, 300}, Sets{certain}, false},     // can't be, but shows nothing
		{Position{2 * e1, 300}, Sets{certain, a}, false},
		{Position{2 * e1, 300}, Sets{b}, false}, // it may be the one before that
		{Position{2 * e1, 300}, nil, false},
	} {
		if a.replacedIn(c.last, c.sets) != c.is {
			t.Errorf("replaced in a log up to %v with %v: %v", c.last, c.sets, !c.is)
		}
	}
	five := testNode(t, "m2", newMemStorage(), "m1", "m2", "m3", "m4", "m5")
	was := Stated{Position{e1, 1}, with(five.founding, "c")}
	less := Stated{Position{2 * e1, 64}, was.Set}
	less.Set.Members = append(slices.Clone(was.Set.Members[:3]), was.Set.Members[4])
	five.sets = Sets{was}
	if s := five.learnFrom([]answer{said("m4", AskResp{Commit: 63, Sets: Sets{was, less}, Self: Witness{Last: less.At}}),
		said("m5", AskResp{Commit: 55, Sets: Sets{was}, Self: Witness{Last: Position{4 * e1, 70}}})}); len(s) != 1 || s[0].At != was.At {
		t.Errorf("a removal that was undone counts: %v", s)
	}

	d := newMemStorage()
	hs := HardState{Number: 4, Numbered: true, Promised: 2 * e1, Disk: 1}
	if err := d.SaveHard(hs); err != nil {
		t.Fatal(err)
	}
	n := testNode(t, "m3", d, "m1", "m2", "m4")
	n.sets = Sets{certain} // it had caught up
	at := Witness{Promised: 2 * e1, Last: b.At}
	say := func(id string, num uint32, r AskResp) answer {
		r.Self, r.Numbered, r.Number, r.Commit = at, true, num, 236
		return said(id, r)
	}
	done, err := n.joinLocked([]answer{say("m1", 0, AskResp{Ready: true, Sets: Sets{certain, b}}), say("m2", 1, AskResp{Ready: true, Sets: Sets{certain, b}}),
		say("m4", 2, AskResp{Recovering: true, Tail: true, Sets: Sets{certain, b}}), say("m7", 3, AskResp{Waiting: true, Sets: Sets{certain, a}})})
	if err != nil || !done {
		t.Errorf("it waits: %v, %v", done, err)
	}
}

// A master that is being removed isn't given another number until that is
// certain: by then it no longer votes by the one that this may take.
func TestAddedAgainTooEarly(t *testing.T) {
	n := testNode(t, "m1", newMemStorage(), "m1", "m2")
	inCluster(t, n, e1)
	n.cfg.Transport, n.cfg.RequestTimeout, n.cfg.Heartbeat = &asked{disk: 5}, time.Second, 20*time.Millisecond
	tm := testTerm(n, 2*e1)
	tm.queue = make(chan *waiter, 1024)
	n.mu.Lock()
	n.mode, tm.start = modeActive, 1
	if err := n.write([]Entry{{Index: 1, Epoch: 2 * e1}}); err != nil {
		t.Fatal(err)
	}
	tm.peers[1].match = 1
	n.advanceLocked(tm)
	if _, err := n.change(tm, n.founding.Members[:1], 2); err != nil || len(n.known()) != 2 {
		t.Fatal(err, n.known())
	}
	n.mu.Unlock()
	defer n.Stop() // not before: it would wait for the lock if this failed above
	learners := func() (c int) {
		n.mu.Lock()
		defer n.mu.Unlock()
		for _, p := range tm.peers {
			if p.learner != 0 {
				c++
			}
		}
		return c
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := n.AddMaster(ctx, "m2", "m2"); err == nil || learners() != 0 {
		t.Fatalf("it is offered another number while its vote is needed: %v", err)
	}
	n.mu.Lock()
	tm.peers[1].match = n.cfg.Storage.Last().Index
	n.advanceLocked(tm)
	left := len(n.known())
	n.mu.Unlock()
	// Only this master knows so far. If it lost its disk now, the others would
	// still need that vote.
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := n.AddMaster(ctx, "m2", "m2"); err == nil || learners() != 0 {
		t.Fatalf("it is offered another number before others know of its removal: %v", err)
	}
	n.spawn(func() { n.propose(tm) })
	n.spawn(n.applyLoop)
	ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if n.AddMaster(ctx, "m2", "m2"); left != 1 || learners() != 1 {
		t.Fatalf("it isn't added afterwards: %d sets, %d learners", left, learners())
	}
}

// asked has a master say that it is there, and nothing else.
type asked struct {
	nobody
	disk uint64
}

func (a *asked) Ask(_ context.Context, m Member, _ *AskReq) (*AskResp, error) {
	return &AskResp{ID: m.ID, Numbered: true, Number: 1, Disk: a.disk}, nil
}

// A master whose disk was replaced by an old copy, from before it was added,
// doesn't take the number it was once offered from a message that comes late. It
// would think that it can't have forgotten anything.
func TestOfferedBeforeItsDiskWasRestored(t *testing.T) {
	d := newMemStorage()
	n := testNode(t, "m4", d, "m1", "m2", "m3")
	old := d.copy()
	r, err := n.HandleAsk(&AskReq{From: Member{0, "m1", "m1"}})
	if err != nil {
		t.Fatal(err)
	}
	offer := &AppendReq{Head: Head{From: Member{0, "m1", "m1"}, To: 3, Cluster: "c", Epoch: e1}, Learner: r.Disk}
	if _, err := n.HandleAppend(offer); err != nil || n.hs.Number != 3 {
		t.Fatal(err)
	}
	n = testNode(t, "m4", old, "m1", "m2", "m3")
	if _, err := n.HandleAppend(offer); err == nil || n.hs.Numbered || !n.hs.Recovering {
		t.Fatalf("%v, %+v", err, n.hs)
	}
}

// A master that recovers copies the log of the one that said it has the newest.
// If that one got an old disk back since, it gives nothing: its log may end with
// what was replaced everywhere else.
func TestNoOldLogForOneThatRecovers(t *testing.T) {
	d := newMemStorage()
	d.Append([]Entry{{Index: 1, Epoch: e1}, {Index: 2, Epoch: e1}})
	n := testNode(t, "m1", d, "m1", "m2")
	inCluster(t, n, e1)
	h := headFrom(n, 1, 0, 1)
	for best, ok := range map[Position]bool{{e1, 2}: true, {e1, 3}: false, {2 * e1, 2}: false} {
		r, err := n.HandleFetch(&FetchReq{Head: h, Recovering: true, Best: best})
		if (err == nil) != ok || ok && len(r.Entries) != 2 {
			t.Errorf("asked for the log up to %v: %+v, %v", best, r, err)
		}
	}
}

// Nor does it take part with a copy from after it was offered its number and
// before it got anything. It doesn't know the cluster then, so the others may not
// tell it that they remember more of it.
func TestCopyFromBeforeItGotAnything(t *testing.T) {
	n := testNode(t, "m4", newMemStorage(), "m4", "m5")
	if err := n.learn(&AppendReq{Head: Head{From: Member{0, "m1", "m1"}, To: 3, Cluster: "c", Epoch: e1}, Learner: n.life}); err != nil || n.hs.Number != 3 {
		t.Fatal(err)
	}
	set := Sets{{Position{e1, 9}, with(Found(masters("m1", "m2", "m3")), "c", "m4")}}
	say := func(num uint32) answer {
		return said(fmt.Sprintf("m%d", num+1), AskResp{Numbered: true, Number: num, Ready: true, Sets: set, Self: Witness{Promised: e1, Last: Position{e1, 20}}})
	}
	if n.joinLocked([]answer{say(0), say(1)}); n.votes() || !n.hs.Recovering {
		t.Fatalf("takes part with nothing: %v, %+v", n.mode, n.hs)
	}
	for range 2 {
		n.joinLocked([]answer{say(0), say(1), say(2)})
	}
	if n.target == nil || *n.target != (Position{e1, 20}) {
		t.Fatal("doesn't recover:", n.target)
	}
}

// A copy of the state, or the end of a log, can be of a later epoch than this
// master has promised, if another took over meanwhile. The one before then has to
// be refused: what it sends contradicts that, and this master would stop.
func TestCopyOfALaterEpoch(t *testing.T) {
	at := Position{2 * e1, 5}
	check := func(t *testing.T, n *Node) {
		h := headFrom(n, 0, 1, e1)
		r, err := n.HandleAppend(&AppendReq{Head: h, Prev: Position{e1, 4}, Entries: []Entry{{Index: 5, Epoch: e1}, {Index: 6, Epoch: e1}}})
		if err != nil || r.OK || r.Promised != 2*e1 || n.Failed() != nil || n.hs.Promised != 2*e1 {
			t.Fatalf("%+v, %v, %v, %+v", r, err, n.Failed(), n.hs)
		}
	}
	t.Run("state", func(t *testing.T) {
		n := testNode(t, "m2", newMemStorage(), "m1", "m2", "m3")
		inCluster(t, n, e1)
		n.cfg.Transport = &hasState{s: &memState{ids: map[string]bool{}, at: at}}
		if err := n.takeSnapshot(context.Background(), Member{2, "m3", "m3"}); err != nil {
			t.Fatal(err)
		}
		check(t, n)
	})
	t.Run("ended before it promised", func(t *testing.T) {
		d := newMemStorage()
		m := testNode(t, "m2", d, "m1", "m2", "m3")
		inCluster(t, m, e1)
		if err := d.Reset(at); err != nil {
			t.Fatal(err)
		}
		n, err := New(Config{ID: "m2", Addr: "m2", Founders: masters("m1", "m2", "m3"), Storage: d, Transport: nobody{}, State: &memState{ids: map[string]bool{}, at: at}})
		if err != nil || n.hs.Promised != 2*e1 || d.hs.Promised != 2*e1 {
			t.Fatal(err, n.hs, d.hs)
		}
	})
	t.Run("log", func(t *testing.T) {
		n := testNode(t, "m2", newMemStorage(), "m1", "m2", "m3")
		inCluster(t, n, e1)
		n.mode, n.target = modeRecovering, &Position{e1, 1}
		n.cfg.Transport = &hasLog{entries: []Entry{{Index: 1, Epoch: e1}, {Index: 2, Epoch: 2 * e1}}}
		n.pull([]answer{said("m3", AskResp{Numbered: true, Number: 2, Self: Witness{Last: Position{2 * e1, 2}}})}, *n.target)
		if n.mode != modeFollowing || n.hs.Promised != 2*e1 {
			t.Fatalf("%v, %+v", n.mode, n.hs)
		}
	})
}

type hasState struct {
	nobody
	s *memState
}

func (h *hasState) Snapshot(context.Context, Member) (io.ReadCloser, error) {
	var b bytes.Buffer
	return io.NopCloser(&b), h.s.Snapshot(&b)
}

type hasLog struct {
	nobody
	entries []Entry
}

func (h *hasLog) Fetch(_ context.Context, _ Member, r *FetchReq) (*FetchResp, error) {
	return &FetchResp{OK: true, Promised: r.Epoch, Entries: h.entries[r.Prev.Index:]}, nil
}

// TestHosts: a majority can be on as few machines as those that masters share.
func TestHosts(t *testing.T) {
	set := func(addrs ...string) Stated {
		var s Set
		for n, a := range addrs {
			s.Members = append(s.Members, Member{uint32(n + 1), a, a + ":7700"})
		}
		return Stated{Set: s}
	}
	for _, x := range []struct {
		sets Sets
		want int
	}{
		{nil, 0},
		{Sets{set("a")}, 1},
		{Sets{set("a", "b")}, 2},
		{Sets{set("a", "b", "c")}, 2},
		{Sets{set("a", "a", "b")}, 1},
		{Sets{set("a", "a", "b", "b", "c")}, 2},
		{Sets{set("a", "b", "c", "d", "e")}, 3},
		{Sets{set("a", "b", "c"), set("a")}, 1}, // both have to have it
		{Sets{set("a"), set("a", "b", "c")}, 1},
	} {
		if got := x.sets.hosts(); got != x.want {
			t.Errorf("%v: %d, want %d", x.sets, got, x.want)
		}
	}
}

// A master that was active and doesn't know that another took over mustn't answer
// what is read: the other may have acknowledged changes since.
func TestReadAsksWhetherItIsStillActive(t *testing.T) {
	for _, other := range []bool{false, true} {
		n := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3")
		inCluster(t, n, e1)
		n.cfg.Transport = &tookOver{other: other}
		tm := testTerm(n, 2*e1)
		n.mu.Lock()
		n.mode = modeActive
		n.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if err := n.ReadBarrier(ctx); (err != nil) != other || other && !errors.Is(err, ErrNotActive) {
			t.Errorf("another took over: %v, and a read: %v", other, err)
		}
		cancel()
		tm.cancel()
		n.Stop()
	}
}

// tookOver is a network where another master may have taken over.
type tookOver struct {
	nobody
	other bool
}

func (f *tookOver) Confirm(_ context.Context, _ Member, r *ConfirmReq) (*ConfirmResp, error) {
	if f.other {
		return &ConfirmResp{Promised: r.Epoch + 1<<16}, nil
	}
	return &ConfirmResp{OK: true, Promised: r.Epoch}, nil
}

// slow has the masters answer each other after a while, and the one that isn't
// there never.
type slow struct {
	nobody
	nodes            map[string]*Node
	prepare, confirm time.Duration
}

func after[T any](ctx context.Context, d time.Duration, fn func() (T, error)) (none T, _ error) {
	select {
	case <-time.After(d):
		return fn()
	case <-ctx.Done():
		return none, ctx.Err()
	}
}

func (s *slow) Prepare(ctx context.Context, m Member, r *PrepareReq) (*PrepareResp, error) {
	if s.nodes[m.ID] == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return after(ctx, s.prepare, func() (*PrepareResp, error) { return s.nodes[m.ID].HandlePrepare(r) })
}

func (s *slow) Confirm(ctx context.Context, m Member, r *ConfirmReq) (*ConfirmResp, error) {
	return after(ctx, s.confirm, func() (*ConfirmResp, error) { return s.nodes[m.ID].HandleConfirm(r) })
}

func (s *slow) Append(ctx context.Context, m Member, r *AppendReq) (*AppendResp, error) {
	if s.nodes[m.ID] == nil {
		return nil, errors.New("no answer")
	}
	return after(ctx, time.Millisecond, func() (*AppendResp, error) { return s.nodes[m.ID].HandleAppend(r) })
}

// Every question to the others has all of its time. A disk that takes nearly as
// long to save a promise would otherwise leave none to confirm it, each time.
func TestTakeOverWithSlowPromises(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := testNode(t, "m1", newMemStorage(), "m1", "m2", "m3"), testNode(t, "m2", newMemStorage(), "m1", "m2", "m3")
		net := &slow{nodes: map[string]*Node{"m1": a, "m2": b}, prepare: 1900 * time.Millisecond, confirm: 300 * time.Millisecond}
		for _, n := range net.nodes {
			inCluster(t, n, e1)
			n.cfg.Transport = net
			n.spawn(n.applyLoop)
		}
		err := a.Activate(t.Context())
		a.Stop()
		b.Stop()
		if err != nil {
			t.Fatal(err)
		}
	})
}
