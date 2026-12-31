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
// told to all watchers as other changes are: whoever takes a lock then gets the
// answer only once the one who had them knows, or has no lease any more.

const lookAgain = 100 * time.Millisecond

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
		if by == 0 || by == session {
			return nil
		}
		h.mu.Lock()
		now := Now()
		if w := h.keeper(by, now); w != nil {
			if w.wanted == nil {
				w.wanted = map[uint64]bool{}
			}
			if !w.wanted[ino] {
				w.wanted[ino] = true
				select {
				case w.wake <- struct{}{}:
				default:
				}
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
