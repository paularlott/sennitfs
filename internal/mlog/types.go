// Package mlog is the masters' replicated log. It keeps every acknowledged
// change on a majority of a fixed set of masters, whatever chooses which of
// them is active: the choice (gossip's leader election) is advice, and being
// wrong about it, or naming two at once, costs time and never data.
//
// docs/design.md has the rules and why they hold. In short: a master promises
// an epoch on disk before it answers, refuses anything from a lower one, and a
// new active master first takes the newest log found among a majority that has
// promised its epoch.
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
	// one step: a crash leaves either the old log or the new.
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
	SaveWitness(peer string, w Witness) error
	Witness(peer string) (Witness, bool)
}

// StateMachine is what the entries change. Apply and Restore are never called
// concurrently with each other.
type StateMachine interface {
	// Applied is the position of the last entry applied, kept with the state.
	Applied() Position
	// Apply applies entries in order as one step and returns a result for each.
	Apply(entries []Entry) ([]any, error)
	// Snapshot writes a consistent copy of the state, which includes Applied.
	Snapshot(w io.Writer) error
	// Restore replaces the state with a copy, as one step.
	Restore(r io.Reader) error
	// Sync makes everything applied durable, before entries are compacted.
	Sync() error
}

// Transport carries requests to other masters. An error means the request may
// or may not have been handled.
type Transport interface {
	Prepare(ctx context.Context, peer string, r *PrepareReq) (*PrepareResp, error)
	Append(ctx context.Context, peer string, r *AppendReq) (*AppendResp, error)
	Fetch(ctx context.Context, peer string, r *FetchReq) (*FetchResp, error)
	Confirm(ctx context.Context, peer string, r *ConfirmReq) (*ConfirmResp, error)
	Ask(ctx context.Context, peer string, r *AskReq) (*AskResp, error)
	Snapshot(ctx context.Context, peer string) (io.ReadCloser, error)
}

type PrepareReq struct {
	From  string
	Epoch uint64
	Last  Position // what the sender has
}

type PrepareResp struct {
	OK       bool
	Promised uint64
	Last     Position
}

// AppendReq carries entries that follow Prev, or none to keep in touch.
type AppendReq struct {
	From    string
	Epoch   uint64
	Prev    Position
	Entries []Entry
	Commit  uint64
	// NeedSnapshot tells a follower that what it lacks is no longer in the
	// active master's log, and to take its state instead.
	NeedSnapshot bool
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
}

// FetchReq asks for the entries after Prev, by a master taking over.
type FetchReq struct {
	From  string
	Epoch uint64
	Prev  Position
}

type FetchResp struct {
	OK           bool
	Promised     uint64
	Entries      []Entry
	Hint         uint64 // when Prev isn't in this log: the index to try as Prev
	NeedSnapshot bool
}

type ConfirmReq struct {
	From  string
	Epoch uint64
}

// ConfirmResp: OK when this master counts and has promised no higher epoch.
type ConfirmResp struct {
	OK       bool
	Promised uint64
}

// AskReq tells what a master has, and asks what the other knows.
type AskReq struct {
	From string
	// Tell is set when Self may be kept as a witness: from a master that is
	// taking part, never one that is starting.
	Tell bool
	// Self is only what a power cut would leave, or a witness might remember
	// what is nowhere any more.
	Self Witness
}

type AskResp struct {
	Self       Witness
	Recovering bool // its data, and so its witnesses, can't be relied on
	Tail       bool // see HardState
	Ready      bool
	Known      bool // whether You holds anything
	You        Witness

	History string // see history.go
	New     bool   // it is new and empty, and has no history yet
	Founded bool   // its log is the first of its history, and nothing was added yet
}

var (
	// ErrNotActive means the request was not started here.
	ErrNotActive = errors.New("not the active master")
	// ErrUnknown means the change may or may not have been made. Ask again
	// with the same request id.
	ErrUnknown = errors.New("outcome unknown: the master stopped being active")
	ErrStopped = errors.New("stopped")

	errReplaced = errors.New("the cluster was rescued from a copy, and masters from before don't count any more")

	errBehind = errors.New("a higher epoch was promised")
)
