package client

import (
	"context"
	"encoding/binary"
	"errors"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/timing"
	"github.com/paularlott/sennitfs/internal/watch"
)

// Journal is a file's journal that this client has: see docs/journals.md. Its
// user keeps what it adds until that is saved by WriteAttrs with By.
type Journal struct {
	c   *Client
	ino uint64
	id  meta.JournalID
	to  []meta.Address
	// At is the log's entry that made it.
	At   uint64
	n    atomic.Uint64 // the last change that has a number
	upto atomic.Uint64 // the last that is in the file
}

const (
	addWithin  = time.Second     // else a journal is given up
	openWithin = 3 * time.Second // a file waits for that once
)

// CanJournal says whether this client can have journals. Without a lease it
// isn't told when one is taken away.
func (c *Client) CanJournal() bool { return c.mem != nil }

// OpenJournal asks for one. Until it is closed, or taken away because somebody
// else wants the file, all others have to ask the master before they see the file.
func (c *Client) OpenJournal(ctx context.Context, ino uint64) (*Journal, error) {
	if !c.Leased() {
		return nil, &meta.Error{Code: meta.Unavailable, Text: "no lease"}
	}
	ctx, cancel := context.WithTimeout(ctx, openWithin)
	defer cancel()
	var o meta.JournalOpened
	_, at, err := c.do(ctx, "journal-open", &meta.OpenJournal{Ino: ino}, &o, nil)
	if err != nil {
		return nil, err
	}
	return &Journal{c: c, ino: ino, id: o.ID, to: o.Servers, At: at}, nil
}

// Leased says whether this client is told of what others change.
func (c *Client) Leased() bool {
	if c.mem == nil {
		return false
	}
	c.mem.mu.Lock()
	defer c.mem.mu.Unlock()
	return c.mem.id != 0 && watch.Now() < c.mem.until
}

// Forget has everything asked for again, also what is being asked for now.
func (c *Client) Forget() {
	if c.mem != nil {
		c.mem.mu.Lock()
		c.mem.forget()
		c.mem.mu.Unlock()
	}
}

// gone is for a file whose journal was taken away before an entry of the log. This
// client may be told so by the answer to a change before it hears of it as others
// do. What it knows of the file is from before.
func (m *memory) gone(ino, at uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.note(string(meta.InodeKey(ino)), at)
	m.dropInode(ino)
}

// Next is the number for the next change.
func (j *Journal) Next() uint64 { return j.n.Add(1) }

// Last is the last that Next gave.
func (j *Journal) Last() uint64 { return j.n.Load() }

// Add sends a change to all of the journal's chunk servers, and returns nil once
// all have it: then it is as good as saved. Changes are added one after another.
// That needs no master, and no lease: a chunk server that takes it wasn't told
// that the journal is sealed, and is asked for all it has before anybody else sees
// the file or gets its locks.
//
// After an error nothing more can be added, and whether this one is in the
// journal isn't known.
func (j *Journal) Add(ctx context.Context, n uint64, mtime int64, l []Span) error {
	defer timing.Of("journal add").Since(time.Now())
	ctx, cancel := context.WithTimeout(ctx, addWithin)
	defer cancel()
	b := PackJournal(mtime, l)
	upto := j.upto.Load()
	errs := make(chan error, len(j.to))
	for _, to := range j.to[1:] {
		go func() { errs <- j.c.cfg.Cluster.AddJournal(ctx, to, j.id, n, upto, b) }()
	}
	err := j.c.cfg.Cluster.AddJournal(ctx, j.to[0], j.id, n, upto, b)
	for range j.to[1:] {
		err = errors.Join(err, <-errs)
	}
	return err
}

// Saved notes that all changes up to one are in the file.
func (j *Journal) Saved(upto uint64) { j.upto.Store(max(upto, j.upto.Load())) }

// By is the context for saving, with WriteAttrs, all changes up to one, with
// whatever else was written since. It fails with JournalGone if the journal was
// taken away. Then all that Add returned nil for is in the file.
func (j *Journal) By(ctx context.Context, upto uint64) context.Context {
	return ByJournal(ctx, &meta.ByJournal{ID: j.id, Upto: upto})
}

// Close gives it up, once all is saved.
func (j *Journal) Close(ctx context.Context) error {
	return j.c.Do(ctx, "journal-close", &meta.CloseJournal{Ino: j.ino, ID: j.id}, nil)
}

type byJournal struct{}

// ByJournal has WriteAttrs change a file by its journal.
func ByJournal(ctx context.Context, by *meta.ByJournal) context.Context {
	return context.WithValue(ctx, byJournal{}, by)
}

func byOf(ctx context.Context) *meta.ByJournal {
	by, _ := ctx.Value(byJournal{}).(*meta.ByJournal)
	return by
}

// PackJournal makes a change for a journal of what was written: the time, and
// then each with where it goes and how long it is.
func PackJournal(mtime int64, l []Span) []byte {
	n := 8
	for _, s := range l {
		n += 12 + len(s.Data)
	}
	b := binary.BigEndian.AppendUint64(make([]byte, 0, n), uint64(mtime))
	for _, s := range l {
		b = binary.BigEndian.AppendUint64(b, uint64(s.Off))
		b = binary.BigEndian.AppendUint32(b, uint32(len(s.Data)))
		b = append(b, s.Data...)
	}
	return b
}
