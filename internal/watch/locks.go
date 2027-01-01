package watch

import (
	"context"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// A session can keep the locks of a file: it gives them out by itself, and the
// masters only know that it does. That is in the log, as locks are, and so lasts
// as long as the session, whoever is active. When another session wants a lock
// there, or to know of one, the watcher that has the session is asked to give
// them back, with those that are taken. It is waited for as long as its lease
// lasts. After that the locks are in the way of others until the session ends,
// as it can't be known which of them are taken.
//
// The one who keeps them gives out none without a lease. A session that ended is
// told to all watchers as other changes are. Whoever takes a lock then waits for
// the one who had them, and only for that one: until it knows, or has no lease any
// more.

const lookAgain = 100 * time.Millisecond

// owed is who kept a file's locks for a session that ended, and the change that
// tells it.
type owed struct {
	who, index uint64
}

// end notes whose sessions ended that kept locks. h.mu is held.
func (h *Hub) end(l []meta.Touched) {
	for _, x := range l {
		if x.Ended == 0 {
			continue
		}
		for id, w := range h.m {
			if w.session != x.Ended || Now() >= w.expires {
				continue
			}
			for _, k := range x.Keys {
				if kind, ino, _ := meta.ParseKey(k); kind == meta.KeyLock {
					h.ended[ino] = owed{id, x.Index}
				}
			}
		}
	}
}

// owes says whether who kept a file's locks may still give them out, as it
// hasn't heard that its session ended. h.mu is held.
func (h *Hub) owes(ino uint64, now time.Duration) bool {
	o, ok := h.ended[ino]
	if !ok {
		return false
	}
	w := h.m[o.who]
	if w != nil && now < w.expires && w.oldest() != 0 && w.oldest() <= o.index {
		return true
	}
	delete(h.ended, ino)
	return false
}

// session notes whose watcher this is.
func (h *Hub) session(who, id uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if w := h.m[who]; w != nil && id != 0 && w.session != id {
		w.session, w.wanted = id, nil
	}
}

// keeper returns the watcher of a session, nil if there is none with a lease.
// h.mu is held.
func (h *Hub) keeper(session uint64, now time.Duration) *watcher {
	for _, w := range h.m {
		if w.session == session && now < w.expires {
			return w
		}
	}
	return nil
}

// FreeLocks has whoever keeps the locks of a file give them back, unless that is
// the session that asks. It returns also when they aren't, as their keeper is cut
// off.
func (h *Hub) FreeLocks(ctx context.Context, session, ino uint64, s *meta.State) error {
	for {
		var by uint64
		if err := s.View(func(v *meta.View) error { by = v.KeptBy(ino); return nil }); err != nil {
			return err
		}
		h.mu.Lock()
		now := Now()
		if by == session || by == 0 && !h.owes(ino, now) {
			h.mu.Unlock()
			return nil
		}
		if by == 0 {
			h.m[h.ended[ino].who].hurry()
		} else if w := h.keeper(by, now); w != nil {
			if w.wanted == nil {
				w.wanted = map[uint64]bool{}
			}
			if !w.wanted[ino] {
				w.wanted[ino] = true
				w.hurry()
			}
		} else if now > h.began+2*Over { // before, it may not have found this master
			h.mu.Unlock()
			return nil
		}
		moved := h.moved
		h.mu.Unlock()
		t := time.NewTimer(lookAgain)
		select {
		case <-moved:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return &meta.Error{Code: meta.Unavailable, Text: "waiting for another to give locks back: " + ctx.Err().Error()}
		}
		t.Stop()
	}
}

// given notes that a session doesn't keep the locks of a file any more.
func (h *Hub) given(session, ino uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, w := range h.m {
		if w.session == session {
			delete(w.wanted, ino)
		}
	}
	h.step()
}

// Tested is to be called before a query is answered, for those about locks.
func (h *Hub) Tested(ctx context.Context, q *meta.Query, s *meta.State) error {
	if q.Name != "test-lock" {
		return nil
	}
	var r meta.QTestLock
	if err := meta.Decode(q.Body, &r); err != nil {
		return &meta.Error{Code: meta.Invalid, Text: err.Error()}
	}
	return h.FreeLocks(ctx, r.Lock.Session, r.Ino, s)
}
