package mlog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type Config struct {
	ID   string
	Addr string // where the others reach this one
	// Founders is the configured list of masters. If it has this one, and none of
	// them has any data, they begin a new cluster, which takes the same list in
	// the same order on each. Otherwise it is only whom to ask: who the masters
	// are is in the log.
	Founders []Member

	Storage   Storage
	State     StateMachine
	Transport Transport
	Logger    *slog.Logger

	RequestTimeout time.Duration // for one request to another master (2s)
	Heartbeat      time.Duration // how often followers hear from the active one (250ms)
	WitnessEvery   time.Duration // how often masters tell each other what they have (1s)
	BatchBytes     int           // most data in one append (1 MiB)
	KeepEntries    uint64        // entries kept for followers that are behind (20000)

	// TrustData starts a master although its data is known to be old or
	// missing. Acknowledged writes can be lost. For an operator with nothing
	// better left.
	TrustData bool
}

type mode int

const (
	modeOutside    mode = iota // not one of the masters, or not yet
	modeStarting               // asking the others whether its data is current
	modeRecovering             // it isn't
	modeFollowing
	modeTaking // over
	modeActive
)

func (m mode) String() string {
	return [...]string{"waiting to be added", "starting", "recovering", "following", "taking over", "active"}[m]
}

// Node is one master's part in the log.
type Node struct {
	from     Position // see From
	cfg      Config
	log      *slog.Logger
	founding Set // of the configured list, without members if this one isn't in it
	begun    time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	spawnMu sync.Mutex // guards adding to wg against Stop waiting for it
	stopped bool

	// promised is the hard state's, readable without mu.
	promised atomic.Uint64

	mu      sync.Mutex // held across writes to Storage
	hs      HardState  // as on the disk
	mode    mode
	sets    Sets              // in the state and the log, from the newest committed one on
	heard   map[string]Member // others that made themselves known, by address
	moved   map[uint32]string // where members say they are now, if the set says otherwise
	leader  Member            // whose epoch it follows
	heardAt time.Time         // when that one last sent something
	seen    uint64            // highest epoch heard of
	commit  uint64
	forgot  map[uint32]bool // masters recovering when last all were asked
	// life is made up at each start, and whenever this master finds that it has
	// forgotten something. It is asked for before it is offered a number, so an
	// offer from before doesn't fit any more. Something on the disk wouldn't do: an
	// old copy of that has it too.
	life    uint64
	target  *Position // what a recovering master has to reach, once known
	joining Set       // the first of the sets it goes by while its log has none
	term    *term     // of the active master, or one taking over
	failed  error
	cramped time.Time // when Storage last had no room for something, or didn't answer
	pulling bool      // taking a snapshot
	rejoin  chan struct{}
	odd     Member // a master of another cluster that was warned of last

	applyMu  sync.Mutex // held while the state machine changes
	applied  atomic.Uint64
	applyCh  chan struct{}
	aheadCh  chan struct{} // there are new entries to work on ahead
	unfit    bool          // the log doesn't go with the state yet, so nothing is applied; with applyMu
	ahead    uint64        // the last one that was, with applyMu
	noAhead  int           // this many times not, as it was for nothing
	waitMu   sync.Mutex
	waiters  map[uint64]*waiter
	applyBus chan struct{} // closed and replaced whenever applied moves
}

// term is what exists only while this master holds an epoch.
type term struct {
	epoch  uint64
	ctx    context.Context
	cancel context.CancelFunc
	start  uint64 // index of its first entry
	peers  map[uint32]*peer
	queue  chan *waiter

	confirmMu   sync.Mutex
	confirmNext *confirmRound
	confirming  bool
}

// peer is another master, as the active one sees it.
type peer struct {
	Member
	match uint64 // what it acknowledged, as one that counts
	has   uint64 // what it has, whether it counts or not
	heard time.Time
	room  Room // on its disk, as it last said
	kick  chan struct{}
	// Of one that is to be added: its Disk, and when that was last asked for.
	learner uint64
	wanted  time.Time
	// gone is when it was removed. It is told of that for a while.
	gone time.Time
}

type waiter struct {
	data  []byte
	epoch uint64
	done  chan struct{}
	res   any
	err   error
}

type confirmRound struct {
	done chan struct{}
	err  error
}

func New(cfg Config) (*Node, error) {
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 2 * time.Second
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = 250 * time.Millisecond
	}
	if cfg.WitnessEvery <= 0 {
		cfg.WitnessEvery = time.Second
	}
	if cfg.BatchBytes <= 0 {
		cfg.BatchBytes = 1 << 20
	}
	if cfg.KeepEntries == 0 {
		cfg.KeepEntries = 20000
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	n := &Node{cfg: cfg, log: cfg.Logger, begun: time.Now(), heard: map[string]Member{}, moved: map[uint32]string{}, rejoin: make(chan struct{}, 1),
		applyCh: make(chan struct{}, 1), aheadCh: make(chan struct{}, 1), waiters: map[uint64]*waiter{}, applyBus: make(chan struct{})}
	seen := map[string]bool{}
	for _, m := range cfg.Founders {
		if seen[m.ID] {
			return nil, fmt.Errorf("master %q is listed twice", m.ID)
		}
		seen[m.ID] = true
	}
	if len(cfg.Founders) >= maxNumber {
		return nil, fmt.Errorf("too many masters")
	}
	if seen[cfg.ID] {
		n.founding = Found(cfg.Founders)
	}
	n.ctx, n.cancel = context.WithCancel(context.Background())

	hs, exists, err := cfg.Storage.Load()
	if err != nil {
		return nil, err
	}
	switch {
	case !exists && cfg.State.Applied().Index > 0:
		return nil, fmt.Errorf("the state has data but the log is missing")
	case !exists:
		// Until every other master has said there is nothing yet, or what
		// there is has been copied, it can't be relied on.
		hs = HardState{Recovering: true, Disk: newDisk()}
		if err := cfg.Storage.SaveHard(hs); err != nil {
			return nil, err
		}
	case hs.Disk == 0:
		return nil, errors.New("the log is of 0.1.0: this version doesn't convert it, 419f722 (0.2.0) does")
	}
	// It may have ended after it copied a state of a later epoch and before it
	// promised that.
	if e := max(cfg.State.Applied().Epoch, cfg.Storage.Last().Epoch); e > hs.Promised {
		hs.Promised = e
		if err := cfg.Storage.SaveHard(hs); err != nil {
			return nil, err
		}
	}
	n.life = newDisk()
	n.hs = hs
	n.mode = modeStarting
	if hs.Recovering {
		n.mode = modeRecovering
	}
	n.promised.Store(hs.Promised)
	n.seen = hs.Promised

	// The state is ahead of the log, or on another branch, when a snapshot was
	// taken and the process ended before the log was reset to match.
	applied := cfg.State.Applied()
	if applied.Index > 0 {
		if e, ok := cfg.Storage.EpochAt(applied.Index); !ok || e != applied.Epoch {
			if ok || applied.Index > cfg.Storage.Last().Index {
				if err := cfg.Storage.Reset(applied); err != nil {
					return nil, err
				}
			} else {
				return nil, fmt.Errorf("the state is at %v but the log starts after %v", applied, cfg.Storage.Base())
			}
		}
	} else if b := cfg.Storage.Base(); b.Index > 0 {
		return nil, fmt.Errorf("the log starts after %v but the state is empty", b)
	}
	n.applied.Store(applied.Index)
	n.commit = applied.Index
	if _, ok := cfg.Storage.EpochAt(hs.Settled); ok {
		n.commitLocked(hs.Settled)
	}
	return n, n.loadSets()
}

// Start begins taking part. Handlers may be called from before.
func (n *Node) Start() {
	n.spawn(n.applyLoop)
	n.spawn(n.witnessLoop)
	n.spawn(n.joinLoop)
}

// spawn runs f in a goroutine that Stop waits for. After Stop it doesn't, and
// returns false: storage may be closed by then.
func (n *Node) spawn(f func()) bool {
	n.spawnMu.Lock()
	defer n.spawnMu.Unlock()
	if !n.stopped {
		n.wg.Go(f)
	}
	return !n.stopped
}

func (n *Node) Stop() {
	n.Deactivate()
	n.cancel()
	n.spawnMu.Lock()
	n.stopped = true
	n.spawnMu.Unlock()
	n.wg.Wait()
	// A handler may be in a write still.
	n.mu.Lock()
	defer n.mu.Unlock()
	n.failed = ErrStopped
}

// Status is for people and tests.
type Status struct {
	ID       string
	Mode     string
	Leader   string
	Promised uint64
	Last     Position
	Base     Position
	Commit   uint64
	Applied  uint64
	Room     Room              `json:",omitempty"` // on its own disk
	Match    map[string]uint64 `json:",omitempty"`
	Version  string            // of SennitFS, if whoever passes this on says it
	Keys     []string          `json:",omitempty"` // ids of the cluster keys it has, in the same way
	Second   string            `json:",omitempty"` // and its address on the storage network
}

func (n *Node) Status() Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := Status{ID: n.cfg.ID, Mode: n.mode.String(), Leader: n.leader.ID, Promised: n.promised.Load(),
		Last: n.cfg.Storage.Last(), Base: n.cfg.Storage.Base(), Commit: n.commit, Applied: n.applied.Load(), Room: n.ownRoom()}
	if n.failed != nil {
		s.Mode = "stopped: " + n.failed.Error()
	}
	if n.term != nil {
		s.Match = map[string]uint64{}
		for _, p := range n.term.peers {
			s.Match[p.ID] = p.has
		}
	}
	return s
}

func newDisk() uint64 { return rand.Uint64() | 1 }

// Ready reports whether this master counts towards a majority.
func (n *Node) Ready() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.votes()
}

// CanLead reports whether it may be asked to become active.
func (n *Node) CanLead() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.canLead() == nil
}

func (n *Node) votes() bool { return n.failed == nil && n.mode >= modeFollowing }

// recovered ends recovering: this master has all it may have acknowledged.
func (n *Node) recovered() error {
	hs := n.hs
	hs.Recovering, hs.Tail = false, false
	if err := n.save(hs); err != nil {
		return err
	}
	n.mode, n.target = modeFollowing, nil
	n.log.Info("recovered", "at", n.cfg.Storage.Last())
	return nil
}

// Active returns the epoch this master is active in. It is what it believes:
// only ReadBarrier and Propose establish it.
func (n *Node) Active() (epoch uint64, ok bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.mode != modeActive {
		return 0, false
	}
	return n.term.epoch, true
}

// From is where the log ended before this one took over the last time.
func (n *Node) From() Position {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.from
}

// Leader is the master whose epoch this one last accepted, "" when unknown.
func (n *Node) Leader() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.leader.ID
}

// Follows says whether an active master was heard from within d.
func (n *Node) Follows(d time.Duration) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.mode == modeFollowing && n.leader.ID != "" && time.Since(n.heardAt) < d
}

// Stalled is how long an active master has gone without a majority answering.
func (n *Node) Stalled() time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.term == nil {
		return 0
	}
	now := time.Now()
	heard := []time.Time{now}
	for _, p := range n.term.peers {
		heard = append(heard, p.heard)
	}
	slices.SortFunc(heard, func(a, b time.Time) int { return b.Compare(a) })
	for _, at := range heard {
		if n.heardSince(at) {
			return now.Sub(at)
		}
	}
	return now.Sub(heard[len(heard)-1])
}

// heardSince says whether a majority has answered since then. mu is held, and
// there is a term.
func (n *Node) heardSince(at time.Time) bool {
	return n.known().quorum(func(num uint32) bool {
		p := n.term.peers[num]
		return num == n.hs.Number || p != nil && !p.heard.Before(at)
	})
}

// save writes the hard state. mu is held. A failure ends this master's part:
// what the disk holds is no longer known.
func (n *Node) save(hs HardState) error {
	if n.failed != nil {
		return n.failed
	}
	if err := n.cfg.Storage.SaveHard(hs); err != nil {
		return n.failLocked(err)
	}
	n.hs = hs
	n.promised.Store(hs.Promised)
	n.seen = max(n.seen, hs.Promised)
	return nil
}

// failLocked ends this master's part after its storage failed. When only room was
// lacking, or the disk doesn't answer, nothing is in doubt: it goes on, but not as
// the active one, as another may do better. mu is held.
func (n *Node) failLocked(err error) error {
	if n.failed == nil && passing(err) {
		why := "no room on the disk"
		if errors.Is(err, ErrStuck) {
			why = "the disk doesn't answer"
		} else if time.Since(n.cramped) > time.Minute {
			n.log.Error("there is no room on this master's disk", "error", err)
		}
		n.cramped = time.Now()
		n.stepDownLocked(why)
		return err
	}
	if n.failed == nil {
		n.failed = fmt.Errorf("master stopped taking part: %w", err)
		n.log.Error("storage failed, this master no longer takes part", "error", err)
		n.stepDownLocked("storage failed")
	}
	return n.failed
}

func (n *Node) ownRoom() Room {
	if s, ok := n.cfg.Storage.(KnowsRoom); ok {
		return s.Room()
	}
	return Enough
}

// Room is how much room there is on the disks of a majority, as far as the
// active master knows, and else on this one's. What needs room for good has to be
// refused by it before it is proposed: a change that fits only on some of the
// disks would wait for ever.
func (n *Node) Room() Room {
	own := n.ownRoom()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.term == nil {
		return own
	}
	quorum := func(most Room) bool {
		return n.known().quorum(func(num uint32) bool {
			if num == n.hs.Number {
				return own <= most
			}
			p := n.term.peers[num]
			return p != nil && p.room <= most && time.Since(p.heard) < 2*n.cfg.RequestTimeout
		})
	}
	switch {
	case quorum(Enough), !quorum(None): // that too few answer is another matter
		return Enough
	case quorum(Little):
		return Little
	}
	return None
}

// Failed returns why this master stopped taking part, if it did.
func (n *Node) Failed() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.failed
}

// promiseLocked raises the promise to epoch, ending any lower epoch held here.
func (n *Node) promiseLocked(epoch uint64) error {
	if epoch <= n.promised.Load() {
		return nil
	}
	if n.term != nil && n.term.epoch < epoch {
		n.stepDownLocked("a higher epoch was promised")
	}
	hs := n.hs
	hs.Promised = epoch
	return n.save(hs)
}

func (n *Node) stepDownLocked(why string) {
	t := n.term
	if t == nil {
		return
	}
	n.log.Info("no longer active", "epoch", t.epoch, "why", why)
	n.term = nil
	n.mode = modeFollowing
	n.leader = Member{}
	t.cancel()
	n.waitMu.Lock()
	for i, w := range n.waiters {
		w.err = ErrUnknown
		close(w.done)
		delete(n.waiters, i)
	}
	n.waitMu.Unlock()
}

// stepDown ends t, if it still is the one held.
func (n *Node) stepDown(t *term, why string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.term == t {
		n.stepDownLocked(why)
	}
}

// Deactivate gives up being active or taking over.
func (n *Node) Deactivate() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stepDownLocked("told to stop")
}

func (n *Node) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-n.ctx.Done():
		return false
	}
}

func (n *Node) call() (context.Context, context.CancelFunc) {
	return context.WithTimeout(n.ctx, n.cfg.RequestTimeout)
}
