package mlog

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type Config struct {
	ID      string
	Members []string // all masters, this one too, in the same order on each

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

	// History is the one this master's data belongs to, "" for the first.
	// Founded is where it began, if that was on this master. Adopt saves the
	// one that a new master joins. See history.go.
	History string
	Founded Position
	Adopt   func(history string) error
}

type mode int

const (
	modeStarting   mode = iota // asking the others whether its data is current
	modeRecovering             // it isn't
	modeFollowing
	modeTaking // over
	modeActive
)

func (m mode) String() string {
	return [...]string{"starting", "recovering", "following", "taking over", "active"}[m]
}

// Node is one master's part in the log.
type Node struct {
	cfg      Config
	log      *slog.Logger
	position int // in Members
	peers    []string
	majority int

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	spawnMu sync.Mutex // guards adding to wg against Stop waiting for it
	stopped bool

	// promised is the hard state's, readable without mu.
	promised atomic.Uint64
	history  atomic.Pointer[string] // nil for a new master that has none yet

	mu      sync.Mutex // held across writes to Storage
	mode    mode
	fresh   bool   // never had data
	tail    bool   // while recovering: see HardState
	leader  string // whose epoch it follows
	seen    uint64 // highest epoch heard of
	commit  uint64
	forgot  map[string]bool // masters recovering when last all were asked
	target  *Position       // what a recovering master has to reach, once known
	term    *term           // of the active master, or one taking over
	failed  error
	pulling bool // taking a snapshot

	applyMu  sync.Mutex // held while the state machine changes
	applied  atomic.Uint64
	applyCh  chan struct{}
	waitMu   sync.Mutex
	waiters  map[uint64]*waiter
	applyBus chan struct{} // closed and replaced whenever applied moves
}

// term is what exists only while this master holds an epoch.
type term struct {
	epoch  uint64
	ctx    context.Context
	cancel context.CancelFunc
	start  uint64 // index of its empty entry
	match  map[string]uint64
	kick   map[string]chan struct{}
	queue  chan *waiter

	confirmMu   sync.Mutex
	confirmNext *confirmRound
	confirming  bool

	heard map[string]time.Time // when each master last answered, for Stalled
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
	pos := slices.Index(cfg.Members, cfg.ID)
	if pos < 0 {
		return nil, fmt.Errorf("master %q isn't in the configured list %v", cfg.ID, cfg.Members)
	}
	if len(cfg.Members) >= epochSlots {
		return nil, fmt.Errorf("too many masters")
	}
	n := &Node{
		cfg: cfg, log: cfg.Logger, position: pos, majority: len(cfg.Members)/2 + 1,
		applyCh: make(chan struct{}, 1), waiters: map[uint64]*waiter{}, applyBus: make(chan struct{}),
	}
	seen := map[string]bool{}
	for _, m := range cfg.Members {
		if seen[m] {
			return nil, fmt.Errorf("master %q is listed twice", m)
		}
		seen[m] = true
		if m != cfg.ID {
			n.peers = append(n.peers, m)
		}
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
		n.fresh = true
		hs.Recovering = true
		if err := cfg.Storage.SaveHard(hs); err != nil {
			return nil, err
		}
	}
	if cfg.TrustData && hs.Recovering {
		n.log.Warn("taking part with data that is known to be incomplete, as told to")
		hs.Recovering, hs.Tail = false, false
		if err := cfg.Storage.SaveHard(hs); err != nil {
			return nil, err
		}
	}
	if cfg.History != "" || hs.Promised > 0 || cfg.Storage.Last() != (Position{}) || cfg.TrustData {
		n.history.Store(&cfg.History)
	} else if !hs.Recovering {
		// It took part in a new cluster, but nothing came of that yet. Another
		// may have been rescued meanwhile.
		hs.Recovering = true
		if err := cfg.Storage.SaveHard(hs); err != nil {
			return nil, err
		}
	}
	n.mode = modeStarting
	if hs.Recovering {
		n.mode, n.tail = modeRecovering, hs.Tail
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
	return n, nil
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
	Match    map[string]uint64 `json:",omitempty"`
}

func (n *Node) Status() Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := Status{ID: n.cfg.ID, Mode: n.mode.String(), Leader: n.leader, Promised: n.promised.Load(),
		Last: n.cfg.Storage.Last(), Base: n.cfg.Storage.Base(), Commit: n.commit, Applied: n.applied.Load()}
	if n.failed != nil {
		s.Mode = "stopped: " + n.failed.Error()
	}
	if n.term != nil {
		s.Match = map[string]uint64{}
		for k, v := range n.term.match {
			s.Match[k] = v
		}
	}
	return s
}

// Ready reports whether this master counts towards a majority, and so may be
// asked to become active.
func (n *Node) Ready() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.votes()
}

func (n *Node) votes() bool { return n.failed == nil && n.mode >= modeFollowing }

// recovered ends recovering: this master has all it may have acknowledged.
func (n *Node) recovered() error {
	if err := n.save(HardState{Promised: n.promised.Load()}); err != nil {
		return err
	}
	n.mode, n.fresh, n.tail, n.target = modeFollowing, false, false, nil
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

// Leader is the master whose epoch this one last accepted, "" when unknown.
func (n *Node) Leader() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.leader
}

// Stalled is how long an active master has gone without a majority answering.
func (n *Node) Stalled() time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.term == nil || len(n.peers) == 0 {
		return 0
	}
	times := []time.Time{}
	for _, p := range n.peers {
		times = append(times, n.term.heard[p])
	}
	slices.SortFunc(times, func(a, b time.Time) int { return b.Compare(a) })
	return time.Since(times[n.majority-2])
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
	n.promised.Store(hs.Promised)
	n.seen = max(n.seen, hs.Promised)
	return nil
}

func (n *Node) failLocked(err error) error {
	if n.failed == nil {
		n.failed = fmt.Errorf("master stopped taking part: %w", err)
		n.log.Error("storage failed, this master no longer takes part", "error", err)
		n.stepDownLocked("storage failed")
	}
	return n.failed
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
	return n.save(HardState{Promised: epoch, Recovering: n.mode == modeRecovering, Tail: n.tail})
}

func (n *Node) stepDownLocked(why string) {
	t := n.term
	if t == nil {
		return
	}
	n.log.Info("no longer active", "epoch", t.epoch, "why", why)
	n.term = nil
	n.mode = modeFollowing
	n.leader = ""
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
