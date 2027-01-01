package watch

import (
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Passed is a watcher as one master tells the next of it, when it hands over.
type Passed struct {
	ID      uint64
	Left    time.Duration // of its lease
	Pending []meta.Touched
	Since   uint64 // see watcher
	Holds   []meta.Held
	By      string
	Session uint64
	Wanted  []uint64
	// Ended are files whose locks its session kept, which ended, and the changes
	// that tell it.
	Ended map[uint64]uint64
}

// fewKeys is up to how many changes a watcher is passed on with. With more it is
// told to forget everything.
const fewKeys = 1000

// Freeze ends a hub: nobody gets a lease any more, or anything else. It returns
// its watchers for Adopt.
func (h *Hub) Freeze() []Passed {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.frozen = true
	now, l := Now(), make([]Passed, 0, len(h.m))
	for id, w := range h.m {
		select {
		case w.wake <- struct{}{}: // who waits here is to ask the next one
		default:
		}
		p := Passed{ID: id, Left: w.expires - now, By: w.by, Session: w.session}
		if p.Left <= 0 {
			continue
		}
		if w.keys > fewKeys {
			w.tooMuch(h.last)
		}
		p.Pending, p.Since = w.pending, w.since
		for tag, x := range w.holds {
			p.Holds = append(p.Holds, meta.Held{Dir: x.dir, Tag: tag})
		}
		for ino := range w.wanted {
			p.Wanted = append(p.Wanted, ino)
		}
		for ino, o := range h.ended {
			if o.who == id && h.owes(ino, now) {
				if p.Ended == nil {
					p.Ended = map[uint64]uint64{}
				}
				p.Ended[ino] = o.index
			}
		}
		l = append(l, p)
	}
	return l
}

// Adopt goes on with the watchers of a hub that was frozen when the newest
// change was last. Their leases count from now, which is later than they did, so
// what they hold is theirs for at least as long as they think. It is to be called
// before anything is published here.
func (h *Hub) Adopt(l []Passed, last uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := Now()
	// Who was a watcher before is one here, so nobody may claim what it held.
	h.began, h.last = now-2*Over, last
	for _, p := range l {
		w := &watcher{expires: now + p.Left, granted: now - Over, pending: p.Pending, since: p.Since, wake: make(chan struct{}, 1), urgent: make(chan struct{}, 1), holds: map[uint64]*hold{}, by: p.By, session: p.Session}
		for _, t := range p.Pending {
			w.keys += len(t.Keys)
		}
		h.m[p.ID] = w
		for ino, index := range p.Ended {
			h.ended[ino] = owed{p.ID, index}
		}
		for _, x := range p.Holds {
			h.add(w, p.ID, x.Dir, x.Tag)
		}
		for _, ino := range p.Wanted {
			if w.wanted == nil {
				w.wanted = map[uint64]bool{}
			}
			w.wanted[ino] = true
		}
	}
}
