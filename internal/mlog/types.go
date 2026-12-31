// Package mlog is the masters' replicated log. It keeps every acknowledged
// change on a majority of the masters, whatever chooses which of them is active: the choice (gossip's leader election) is advice, and being
// wrong about it, or naming two at once, costs time and never data.
//
// docs/design.md has the rules and why they hold. In short: a master promises
// an epoch on disk before it answers, refuses anything from a lower one, and a
// new active master first takes the newest log found among a majority that has
// promised its epoch. Who the masters are is itself in the log: see sets.go.
package mlog

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// Position orders logs: the newer is the one whose last entry has the higher
// epoch and, for equal epochs, the higher index.
type Position struct {
	Epoch uint64
	Index uint64
}

func (p Position) Less(o Position) bool {
	if p.Epoch != o.Epoch {
		return p.Epoch < o.Epoch
	}
	return p.Index < o.Index
}

func (p Position) String() string { return fmt.Sprintf("%d@%d", p.Index, p.Epoch) }

// Entry is one record of the log. An entry without data is the empty one an
// active master starts its epoch with.
type Entry struct {
	Index uint64
	Epoch uint64
	Data  []byte
	Set   bool // Data is a set of masters, and not for the state machine to read
}

func (e Entry) pos() Position { return Position{Epoch: e.Epoch, Index: e.Index} }

// HardState is what a master must never forget.
type HardState struct {
	Promised   uint64
	Recovering bool // its data can't be trusted to hold what it acknowledged
	// Tail is set with Recovering when only entries at the end of the log can
	// be missing, as after a power cut with flushing in the background. Its
	// promises are all there.
	Tail bool

	// Disk is a random number, made up when this data was begun: another one
	// means that everything from before is forgotten.
	Disk uint64
	// Number is this master's in the set, if Numbered.
	Number   uint32
	Numbered bool
	// Founding is the set this master began a new cluster with. It counts until
	// there is one in the log.
	Founding string
	// Settled is the index of the newest set known to be committed.
	Settled uint64
	// Gone is the furthest that others remembered this master's log to go when it
	// last recovered. If nobody had that any more, it isn't missing from it.
	Gone Position
}

// Witness is what one master last said of itself.
type Witness struct {
	Promised uint64
	Last     Position
}

// Storage keeps the log. Every write is durable (to the degree the
// configuration asks for) when the method returns. Calls that write are never
// made concurrently; reads may be concurrent with them.
type Storage interface {
	// Load returns the hard state, and false when this storage is new.
	Load() (HardState, bool, error)
	SaveHard(HardState) error
	// Append removes every entry from entries[0].Index on and adds entries, as
	// one step: a crash leaves either the old log or the new. With a set among
	// them, they are on the disk when it returns, whatever the configuration.
	Append(entries []Entry) error
	// Read returns entries from index on, up to about maxBytes but at least
	// one, ending before the first missing one.
	Read(index uint64, maxBytes int) ([]Entry, error)
	// EpochAt returns the epoch of an entry, or of the base.
	EpochAt(index uint64) (uint64, bool)
	Last() Position
	// Flushed is what Last would be after a power cut now, or less.
	Flushed() Position
	// Base is the position before the first entry kept.
	Base() Position
	// Compact forgets entries up to and including index, which becomes the base.
	Compact(index uint64) error
	// Reset drops the whole log and starts it after base.
	Reset(base Position) error
	// Witnesses are kept by the masters' numbers.
	SaveWitness(peer string, w Witness) error
	Witness(peer string) (Witness, bool)
}

// ErrNoRoom is what Storage returns when there is no room to write something.
// Nothing changed, and the same can be asked for again. After any other error it
// isn't known what is on the disk.
var ErrNoRoom = errors.New("no room on the master's disk")

// ErrStuck is what Storage returns when the disk doesn't answer. What was to be
// written doesn't count, but can be there after a restart.
var ErrStuck = errors.New("the master's disk doesn't answer")

// passing says that an error is no reason to end this master's part for good.
func passing(err error) bool { return errors.Is(err, ErrNoRoom) || errors.Is(err, ErrStuck) }

// Room is how much of it there is on a disk, or on enough of the masters' disks.
type Room int

const (
	Enough Room = iota
	Little
	None // for anything that can be left: the rest goes on as long as it can
)

// KnowsRoom is a Storage that says how much there is.
type KnowsRoom interface{ Room() Room }

// StateMachine is what the entries change. Apply and Restore are never called
// concurrently with each other.
type StateMachine interface {
	// Applied is the position of the last entry applied, kept with the state.
	Applied() Position
	// Set is the last set of masters applied and where it was, nil for none. It
	// is part of the state, and so of a snapshot.
	Set() (Position, []byte, error)
	// Apply applies entries in order as one step and returns a result for each.
	Apply(entries []Entry) ([]any, error)
	// Snapshot writes a consistent copy of the state, which includes Applied.
	Snapshot(w io.Writer) error
	// Restore replaces the state with a copy, as one step.
	Restore(r io.Reader) error
	// Sync makes everything applied durable, before entries are compacted. It
	// returns ErrNoRoom when that can't be now.
	Sync() error
}

// WorksAhead is a StateMachine that can work out what entries change before a
// majority of the masters has them, while they are on their way. It keeps that
// to itself. Apply may then get the same entries next, or others, even with the
// same index, as what isn't on a majority can be replaced. It is never called
// concurrently with Apply or Restore.
type WorksAhead interface {
	WorkAhead(entries []Entry) error
}

// Transport carries requests to other masters. An error means the request may
// or may not have been handled.
type Transport interface {
	Prepare(ctx context.Context, peer Member, r *PrepareReq) (*PrepareResp, error)
	Append(ctx context.Context, peer Member, r *AppendReq) (*AppendResp, error)
	Fetch(ctx context.Context, peer Member, r *FetchReq) (*FetchResp, error)
	Confirm(ctx context.Context, peer Member, r *ConfirmReq) (*ConfirmResp, error)
	Ask(ctx context.Context, peer Member, r *AskReq) (*AskResp, error)
	Snapshot(ctx context.Context, peer Member) (io.ReadCloser, error)
}

// Head begins each request but Ask.
type Head struct {
	From     Member
	To       uint32 // the number of the master it is meant for
	Cluster  string // see Set
	Founders string
	Epoch    uint64
}

type PrepareReq struct {
	Head
	Last Position // what the sender has
}

type PrepareResp struct {
	OK       bool
	Promised uint64
	Last     Position
}

// AppendReq carries entries that follow Prev, or none to keep in touch.
type AppendReq struct {
	Head
	Prev    Position
	Entries []Entry
	Commit  uint64
	// NeedSnapshot tells a follower that what it lacks is no longer in the
	// active master's log, and to take its state instead.
	NeedSnapshot bool
	// Learner is the Disk of the answer (AskResp) of a master that is to be added and only catches up.
	// It takes the number in To. 0 for others.
	Learner uint64
}

type AppendResp struct {
	OK       bool
	Promised uint64
	// Match is the last index known to equal the active master's log, when OK.
	Match uint64
	// Hint is the index to try as the next one, when not OK.
	Hint uint64
	// Votes is false for a master that doesn't count towards a majority.
	Votes bool
	// Room is how much there is on its disk. With NoRoom these entries didn't fit.
	Room   Room
	NoRoom bool
}

// FetchReq asks for the entries after Prev.
type FetchReq struct {
	Head
	Prev Position
	// Recovering is set by one that only wants what it lacks, and holds no epoch.
	Recovering bool
	// Best is how far that one needs the log, as this master said it has it.
	Best Position
}

type FetchResp struct {
	OK           bool
	Promised     uint64
	Entries      []Entry
	Hint         uint64 // when Prev isn't in this log: the index to try as Prev
	NeedSnapshot bool
}

type ConfirmReq struct{ Head }

// ConfirmResp: OK when this master counts and has promised no higher epoch.
type ConfirmResp struct {
	OK       bool
	Promised uint64
}

// AskReq tells what a master has, and asks what the other knows.
type AskReq struct {
	From     Member
	Numbered bool // From has its number
	Cluster  string
	Founders string
	// Tell is set when Self may be kept as a witness: from a master that is
	// taking part, never one that is starting.
	Tell bool
	// Self is only what a power cut would leave, or a witness might remember
	// what is nowhere any more.
	Self Witness
}

type AskResp struct {
	ID         string
	Number     uint32
	Numbered   bool // it knows its number
	Disk       uint64
	Founders   string   // of the list it is configured with, or began with
	Sets       Sets     // that count, as far as it knows
	Commit     uint64   // how far those cover the log
	Moved      []Member // those that say they are elsewhere than the sets have it
	Self       Witness
	Recovering bool // its data, and so its witnesses, can't be relied on
	Tail       bool // see HardState
	Ready      bool
	// Waiting is a master that is to be added, or just was and doesn't know. It
	// has forgotten nothing.
	Waiting bool
	Known   bool // whether You holds anything
	You     Witness
}

var (
	// ErrNotActive means the request was not started here.
	ErrNotActive = errors.New("not the active master")
	// ErrUnknown means the change may or may not have been made. Ask again
	// with the same request id.
	ErrUnknown = errors.New("outcome unknown: the master stopped being active")
	ErrStopped = errors.New("stopped")
	// ErrLater means that the masters can't be changed just now.
	ErrLater = errors.New("not just now")
	// ErrSelf means that the active master can't be removed by itself.
	ErrSelf = errors.New("the active master has to hand over first")

	errBehind = errors.New("a higher epoch was promised")
)
