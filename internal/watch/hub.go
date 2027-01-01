// Package watch lets gateways keep metadata in memory.
//
// A gateway that does so is a watcher at the active master. It holds a lease,
// which it renews all the time, and it is told of every change to what it may
// have in memory. Nobody waits until it has heard: a change is acknowledged once
// the masters have it, however many watchers there are and however slow one is.
// So for a moment a gateway can give out what was there before. It is for the
// gateway to see that it is still told: without a lease it forgets everything.
//
// Where that moment would do harm the answer itself has what the gateway hasn't
// heard of yet: see News.
//
// A lease counts from when the gateway sent the request, which the master
// answers only after a majority has confirmed that it is still the active one.
// Another that takes over got its majority later than that, and answers nobody
// until all leases given before are over.
//
// A watcher can also hold a folder: see hold.go.
package watch

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

const (
	// Lease is for how long what is in memory can be used after the request.
	Lease = time.Second
	// Over is when the master takes a lease to be over: later, as clocks don't
	// run at quite the same speed.
	Over = Lease + Lease/8
	// linger is how long a request waits for something to report. It is most of
	// what clients cost that do nothing: 800 of them took a master 28% of a core
	// with 200 ms. It has to be well below half of Lease, which counts from the
	// request: the next answer comes two of these after it. What is left is for
	// an answer that is late.
	linger = 400 * time.Millisecond
	// each is how long a watcher waits after one report for the next, for every
	// watcher there is: with many, each is told of more changes at once, and the
	// master answers no more than 10,000 times a second. At most is slowest.
	each    = 100 * time.Microsecond
	slowest = 100 * time.Millisecond
	// newsMost is how many keys go along with an answer.
	newsMost = 1000
	// most is how many changes are kept for one watcher. Beyond it is told to
	// forget everything.
	most = 100_000
)

// Hub has the watchers of one master for the time it is active.
type Hub struct {
	mu    sync.Mutex
	m     map[uint64]*watcher
	last  uint64        // the newest change
	moved chan struct{} // closed when a watcher got further, or went

	began  time.Duration
	holds  map[uint64]*hold // by folder
	filler *Filler
	// TakeIn, if set, returns once a file has no journal: see package journal.
	TakeIn  func(ctx context.Context, ino uint64) error
	tickets map[uint64]uint64 // changes being made: number, by whom
	ticket  uint64
	ended   map[uint64]owed // files whose locks a session kept that has ended
	quiet   chan struct{}   // while a snapshot is made: closed when that is done
	frozen  bool            // handed over: see pass.go
}

var errFrozen = &meta.Error{Code: meta.NotActive}

type watcher struct {
	expires time.Duration
	granted time.Duration
	pending []meta.Touched // not known to be dealt with, oldest first
	keys    int
	// since is set while the first of pending is to forget everything in place of
	// more than is kept: the oldest change not known to be dealt with.
	since   uint64
	wake    chan struct{}
	urgent  chan struct{}    // somebody waits for what it holds
	told    time.Duration    // last
	holds   map[uint64]*hold // by tag
	by      string           // the key it came with. With another nobody is this watcher
	session uint64           // its own, once it has one
	wanted  map[uint64]bool  // files whose locks others want: see locks.go
}

// oldest is the first change that a watcher isn't known to have dealt with, 0
// for none.
func (w *watcher) oldest() uint64 {
	if len(w.pending) == 0 {
		return 0
	}
	if w.since != 0 {
		return w.since
	}
	return w.pending[0].Index
}

// tooMuch replaces all that is pending by one: to forget everything.
func (w *watcher) tooMuch(last uint64) {
	w.since = w.oldest()
	w.pending, w.keys = []meta.Touched{{Index: last, All: true}}, 0
}

// knows takes in that a watcher dealt with the changes up to ack, and says
// whether that is news.
func (w *watcher) knows(ack uint64) bool {
	n := 0
	for n < len(w.pending) && w.pending[n].Index <= ack {
		w.keys -= len(w.pending[n].Keys)
		n++
	}
	if n > 0 {
		w.keys, w.since = max(w.keys, 0), 0
		w.pending = append([]meta.Touched(nil), w.pending[n:]...)
		return true
	}
	if w.since != 0 && ack >= w.since { // it was told these before there were too many
		w.since = ack + 1
		return true
	}
	return false
}

// NewHub makes one that has unfilled folders filled by f, when they are in the
// way of somebody.
func NewHub(f *Filler) *Hub {
	return &Hub{filler: f, m: map[uint64]*watcher{}, moved: make(chan struct{}), began: Now(), holds: map[uint64]*hold{}, tickets: map[uint64]uint64{}, ended: map[uint64]owed{}}
}

// gone drops a watcher and what it holds. h.mu is held.
func (h *Hub) gone(id uint64) {
	if w := h.m[id]; w != nil {
		for _, x := range w.holds {
			delete(h.holds, x.dir)
		}
		delete(h.m, id)
		h.step()
	}
}

// Publish notes changes, and lets the watchers know. It waits for none of them.
// It is to be called before anybody can see the changes.
func (h *Hub) Publish(l []meta.Touched) {
	if len(l) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last = l[len(l)-1].Index
	plain := l
	if slices.ContainsFunc(l, func(x meta.Touched) bool { return x.Keyed }) {
		plain = slices.DeleteFunc(slices.Clone(l), func(x meta.Touched) bool { return x.Keyed })
	}
	count := func(l []meta.Touched) (n int) {
		for _, x := range l {
			n += len(x.Keys)
		}
		return n
	}
	all, some := count(l), count(plain)
	h.end(l)
	for _, w := range h.m {
		news, n := l, all
		if w.by == "" {
			news, n = plain, some
		}
		// Who made a change isn't told: it would forget what the answer just said.
		if own := func(x meta.Touched) bool { return x.By != 0 && x.By == w.session }; slices.ContainsFunc(news, own) {
			news = slices.DeleteFunc(slices.Clone(news), own)
			n = count(news)
		}
		if len(news) == 0 {
			continue
		}
		w.pending, w.keys = append(w.pending, news...), w.keys+n
		if w.keys > most {
			w.tooMuch(h.last)
		}
		w.nudge()
	}
}

func (w *watcher) nudge() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// hurry is for what somebody waits for. h.mu is held.
func (w *watcher) hurry() {
	w.nudge()
	select {
	case w.urgent <- struct{}{}:
	default:
	}
}

// News is what a watcher hasn't said that it heard of. It goes along with an
// answer after which the watcher must not go by anything older: that it holds a
// folder, that it has a lock, or that a change was refused.
func (h *Hub) News(id uint64) []meta.Touched {
	h.mu.Lock()
	defer h.mu.Unlock()
	w := h.m[id]
	if w == nil {
		return nil
	}
	if w.keys > newsMost {
		return []meta.Touched{{Index: h.last, All: true}}
	}
	return w.pending[:len(w.pending):len(w.pending)]
}

// Of says whether a watcher came with a key, or isn't here.
func (h *Hub) Of(id uint64, by string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	w := h.m[id]
	return id == 0 || w == nil || w.by == by
}

// Last is the newest change there is.
func (h *Hub) Last() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

func (h *Hub) step() {
	close(h.moved)
	h.moved = make(chan struct{})
}

// Poll answers a watcher. confirm returns once it is certain that this master
// was the active one after it was called.
func (h *Hub) Poll(ctx context.Context, r *meta.Watch, confirm func(context.Context) error) (*meta.Watched, error) {
	came := Now()
	h.mu.Lock()
	if h.frozen {
		h.mu.Unlock()
		return nil, errFrozen
	}
	w := h.m[r.ID]
	if w != nil && w.by != r.By {
		h.mu.Unlock()
		return nil, &meta.Error{Code: meta.NoWatcher}
	}
	if r.Leave {
		h.gone(r.ID)
		h.mu.Unlock()
		return &meta.Watched{}, nil
	}
	if r.ID != 0 && w == nil {
		h.mu.Unlock()
		return nil, &meta.Error{Code: meta.NoWatcher}
	}
	if w != nil {
		if r.Session != 0 && w.session != r.Session {
			w.session, w.wanted = r.Session, nil
			h.step() // somebody may be looking for it
		}
		for _, tag := range r.Release {
			h.release(w, tag)
		}
		if r.Quick {
			h.mu.Unlock()
			return &meta.Watched{ID: r.ID}, nil
		}
		if w.knows(r.Ack) {
			h.step()
		}
	}
	h.mu.Unlock()

	id, out := r.ID, &meta.Watched{}
	if w == nil || came-w.granted > Lease/5 {
		if err := confirm(ctx); err != nil {
			return nil, err
		}
		h.mu.Lock()
		if h.frozen {
			h.mu.Unlock()
			return nil, errFrozen
		}
		if w == nil {
			for id == 0 || h.m[id] != nil {
				id = rand.Uint64()
			}
			w = &watcher{wake: make(chan struct{}, 1), urgent: make(chan struct{}, 1), holds: map[uint64]*hold{}, by: r.By, session: r.Session}
			h.m[id] = w
			h.step()
			// Until Over nobody was answered here: they can go on.
			for _, x := range r.Holds {
				if came < h.began+Over && h.add(w, id, x.Dir, x.Tag) {
					out.Held = append(out.Held, x.Tag)
				}
			}
		} else if h.m[id] != w { // given up meanwhile
			h.mu.Unlock()
			return nil, &meta.Error{Code: meta.NoWatcher}
		}
		w.granted, w.expires = came, came+Over
		h.mu.Unlock()
		out.Granted = true
	}
	out.ID = id
	if r.ID != 0 { // a new one wants to know at once
		t := time.NewTimer(linger)
		select {
		case <-w.wake:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
		t.Stop()
		if err := h.gather(ctx, w); err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.frozen {
		return nil, errFrozen
	}
	if h.m[id] != w {
		return nil, &meta.Error{Code: meta.NoWatcher}
	}
	w.told = Now()
	for _, c := range []chan struct{}{w.wake, w.urgent} { // all there is goes out now
		select {
		case <-c:
		default:
		}
	}
	out.Touched = w.pending[:len(w.pending):len(w.pending)]
	for tag, x := range w.holds {
		if x.recalled {
			out.Recall = append(out.Recall, tag)
		}
	}
	for ino := range w.wanted {
		out.Locks = append(out.Locks, ino)
	}
	return out, nil
}

// gather waits a moment for more to report, if the watcher was told something just
// now and there are many. It doesn't when somebody wants what the watcher holds.
func (h *Hub) gather(ctx context.Context, w *watcher) error {
	h.mu.Lock()
	d := w.told + min(time.Duration(len(h.m))*each, slowest) - Now()
	wanted := len(w.wanted) > 0
	for _, x := range w.holds {
		wanted = wanted || x.recalled
	}
	h.mu.Unlock()
	if d <= 0 || wanted {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-w.urgent:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// Behind is how many watchers with a lease haven't said that they know of all
// there is.
func (h *Hub) Behind() (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, w := range h.m {
		if len(w.pending) > 0 && Now() < w.expires {
			n++
		}
	}
	return n
}

// Has says whether somebody is a watcher here.
func (h *Hub) Has(id uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return id != 0 && h.m[id] != nil
}
