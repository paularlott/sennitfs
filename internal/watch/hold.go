package watch

import (
	"context"
	"errors"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// A watcher that is making many files in a folder can hold it. While it does,
// it makes them in its own memory first and tells the master a moment later,
// each complete and in one change. Nobody else has anything of that folder in
// memory then, and whoever asks the master for it, or wants to change something
// in it, has to wait: the hold is called back, and the holder first hands over
// all that it made. One that doesn't answer loses the hold with its lease.
//
// The folder's own attributes are part of it, as they change with what is made.
//
// To hold a folder that others may know, it takes the command "hold". That is
// an entry of the log, by which they forget the folder, and answers to them
// that are on their way from before it aren't kept.

type hold struct {
	dir, tag, by uint64
	recalled     bool
}

// add is with h.mu held.
func (h *Hub) add(w *watcher, by, dir, tag uint64) bool {
	if h.holds[dir] != nil || w.holds[tag] != nil {
		return false
	}
	x := &hold{dir: dir, tag: tag, by: by}
	h.holds[dir], w.holds[tag] = x, x
	return true
}

func (h *Hub) release(w *watcher, tag uint64) {
	if x := w.holds[tag]; x != nil {
		delete(w.holds, tag)
		delete(h.holds, x.dir)
		h.step()
	}
}

// Release takes back a hold that came to nothing.
func (h *Hub) Release(who, tag uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if w := h.m[who]; w != nil {
		h.release(w, tag)
	}
}

// Hold gives a folder to a watcher, unless another has it. Changes by others
// that began before may not have noticed: they are waited for.
func (h *Hub) Hold(ctx context.Context, who, dir, tag uint64) bool {
	h.mu.Lock()
	w := h.m[who]
	if w == nil || !h.add(w, who, dir, tag) {
		h.mu.Unlock()
		return false
	}
	before := h.ticket
	for {
		busy := false
		for n, by := range h.tickets {
			busy = busy || n <= before && by != who
		}
		if x := w.holds[tag]; busy && (x == nil || x.recalled) {
			// One of those is waiting for this very hold, which can't be
			// given back before it was given.
			h.release(w, tag)
			h.mu.Unlock()
			return false
		}
		if !busy {
			h.mu.Unlock()
			return true
		}
		moved := h.moved
		h.mu.Unlock()
		select {
		case <-moved:
		case <-ctx.Done():
			h.Release(who, tag)
			return false
		}
		h.mu.Lock()
	}
}

// Enter is to be called before a change that isn't a hold looks at who holds
// what, and what it returns after the change was made.
func (h *Hub) Enter(who uint64) (leave func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ticket++
	n := h.ticket
	h.tickets[n] = who
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.tickets, n)
		if len(h.holds) > 0 {
			h.step()
		}
	}
}

// Free calls back holds until nobody but who holds any of the folders that
// reads tells of. It is asked again after each time, as what was handed over
// can lead elsewhere.
func (h *Hub) Free(ctx context.Context, who uint64, reads func(saw func(dir uint64)) error) (waited bool, err error) {
	for {
		h.mu.Lock()
		others := 0
		for id, w := range h.m {
			if id != who {
				others += len(w.holds)
			}
		}
		h.mu.Unlock()
		if others == 0 {
			return waited, nil
		}
		dirs := map[uint64]bool{}
		if err := reads(func(dir uint64) { dirs[dir] = true }); err != nil {
			return waited, err
		}
		had, err := h.recall(ctx, dirs, who)
		if err != nil || !had {
			return waited, err
		}
		waited = true
	}
}

func (h *Hub) recall(ctx context.Context, dirs map[uint64]bool, who uint64) (had bool, err error) {
	for {
		h.mu.Lock()
		now, next := Now(), time.Duration(0)
		for dir := range dirs {
			x := h.holds[dir]
			if x == nil || x.by == who {
				continue
			}
			had = true
			w := h.m[x.by]
			if now >= w.expires {
				h.gone(x.by)
				continue
			}
			if next == 0 || w.expires < next {
				next = w.expires
			}
			if !x.recalled {
				x.recalled = true
				h.step()
				select {
				case w.wake <- struct{}{}:
				default:
				}
			}
		}
		moved := h.moved
		h.mu.Unlock()
		if next == 0 {
			return had, nil
		}
		t := time.NewTimer(next - now + time.Millisecond)
		select {
		case <-moved:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return had, ctx.Err()
		}
		t.Stop()
	}
}

// Command makes a change for a client, by do, after calling back what is held
// by others of what it looks at, filling folders that are in the way and taking
// in files' journals.
func (h *Hub) Command(ctx context.Context, who uint64, c *meta.Command, s *meta.State, do func() (*meta.Reply, error)) (*meta.Reply, error) {
	switch c.Op {
	case "snapshot":
		defer h.hush()()
	case "journal-open":
		h.hushed(ctx)
	}
	for tag := c.Hold; ; {
		c.Hold = tag
		r, err := h.command(ctx, who, c, s, do)
		way := err
		if err == nil && r.Err != nil {
			way = r.Err
		}
		if !inTheWay(way) {
			return r, err
		}
		if err := h.clear(ctx, way); err != nil {
			return nil, err
		}
	}
}

// hush has no journals opened until what it returns is called. A snapshot is of a
// moment when there are none, and with some files changed all the time they would
// be back before all were taken in.
func (h *Hub) hush() (end func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	mine := make(chan struct{})
	if h.quiet == nil {
		h.quiet = mine
	}
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.quiet == mine {
			h.quiet = nil
		}
		close(mine)
	}
}

// maxHush is how long opening a journal waits for a snapshot, in case that waits
// for the same client in turn.
const maxHush = 3 * time.Second

func (h *Hub) hushed(ctx context.Context) {
	h.mu.Lock()
	c := h.quiet
	h.mu.Unlock()
	if c == nil {
		return
	}
	t := time.NewTimer(maxHush)
	defer t.Stop()
	select {
	case <-c:
	case <-t.C:
	case <-ctx.Done():
	}
}

// inTheWay says whether an error is about something that clear can do away with.
func inTheWay(err error) bool {
	c := meta.CodeOf(err)
	return c == meta.Unfilled || c == meta.Journaled
}

func (h *Hub) clear(ctx context.Context, err error) error {
	var e *meta.Error
	errors.As(err, &e)
	if e.Code == meta.Unfilled {
		return h.filler.Fill(ctx, e.Ino)
	}
	if h.TakeIn == nil {
		return &meta.Error{Code: meta.Unavailable, Text: err.Error()}
	}
	if err := h.TakeIn(ctx, e.Ino); err != nil {
		return err
	}
	// Who asks isn't waited for before its own request is answered. But this was
	// a change by the master, which it has to know of like everybody else.
	return h.Wait(ctx, h.Last(), 0)
}

func (h *Hub) command(ctx context.Context, who uint64, c *meta.Command, s *meta.State, do func() (*meta.Reply, error)) (*meta.Reply, error) {
	tag := c.Hold
	c.Hold = 0
	if tag != 0 {
		dir := uint64(0)
		switch c.Op {
		case "make":
			var r meta.Make
			if meta.Decode(c.Body, &r) == nil && r.Kind == meta.Dir {
				dir = r.Ino
			}
		case "hold":
			var r meta.Hold
			if meta.Decode(c.Body, &r) == nil {
				dir = r.Dir
			}
		}
		if dir == 0 || !h.Hold(ctx, who, dir, tag) {
			if tag = 0; c.Op == "hold" {
				return nil, &meta.Error{Code: meta.Locked, Text: "held by another"}
			}
		}
	}
	h.session(who, c.Session)
	if c.Op == "lock" {
		var r meta.TakeLock
		if meta.Decode(c.Body, &r) == nil {
			if err := h.FreeLocks(ctx, c.Session, r.Ino, s); err != nil {
				return nil, err
			}
		}
	}
	defer h.Enter(who)()
	_, err := h.Free(ctx, who, func(saw func(uint64)) error {
		if c.Op == "clone" || c.Op == "snapshot" { // what others made in there and have not told is to be copied as well
			if err := h.within(c, s, saw); err != nil {
				return err
			}
		}
		return s.Reads(c, saw)
	})
	if err != nil {
		h.Release(who, tag)
		if inTheWay(err) {
			return nil, err
		}
		return nil, &meta.Error{Code: meta.Unavailable, Text: err.Error()}
	}
	r, err := do()
	if c.Op == "lock-give" && err == nil {
		var g meta.GiveLocks
		if meta.Decode(c.Body, &g) == nil {
			h.given(c.Session, g.Ino)
		}
	}
	if tag != 0 {
		if err != nil || r.Err != nil {
			h.Release(who, tag)
		} else {
			x := *r
			x.Held, r = true, &x
		}
	}
	return r, err
}

// Query answers a query by run, after calling back what is held by others of
// what it looks at.
func (h *Hub) Query(ctx context.Context, who uint64, run func(saw func(dir uint64)) (*meta.Answer, error)) (a *meta.Answer, err error) {
	for {
		dirs := map[uint64]bool{}
		if a, err = run(func(dir uint64) { dirs[dir] = true }); err != nil {
			return nil, err
		}
		if a != nil && a.Err != nil && inTheWay(a.Err) {
			if err := h.clear(ctx, a.Err); err != nil {
				return nil, err
			}
			continue
		}
		if had, err := h.recall(ctx, dirs, who); err != nil {
			return nil, &meta.Error{Code: meta.Unavailable, Text: err.Error()}
		} else if !had {
			return a, nil
		}
	}
}

// within tells of the folders held in the one that is to be cloned.
func (h *Hub) within(c *meta.Command, s *meta.State, saw func(uint64)) error {
	var r meta.Clone
	var n meta.TakeSnapshot
	var err error
	if c.Op == "clone" {
		err = meta.Decode(c.Body, &r)
	} else if err = meta.Decode(c.Body, &n); err == nil {
		err = s.View(func(v *meta.View) error {
			b, err := v.Bucket(n.Bucket)
			if err == nil {
				r.From = b.Root
			}
			return err
		})
		if meta.CodeOf(err) == meta.NoBucket {
			return nil // which it is refused with
		}
	}
	if err != nil {
		return &meta.Error{Code: meta.Invalid, Text: err.Error()}
	}
	h.mu.Lock()
	var held []uint64
	for dir := range h.holds {
		held = append(held, dir)
	}
	h.mu.Unlock()
	return s.View(func(v *meta.View) error {
		for _, dir := range v.Within(r.From, held) {
			saw(dir)
		}
		return nil
	})
}
