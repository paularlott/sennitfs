package master

import (
	"math/rand/v2"
	"net"
	"slices"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// A write counts once a bucket's write copies are there. The active master
// hears of each such chunk as the change is applied, and has other chunk
// servers fetch it. What it forgets, as when another takes over, the next round
// over all chunks finds.

type late struct {
	todo   []lateChunk
	on     map[meta.Hash]bool // those in todo, being made, or waiting to be tried again
	missed bool               // some were too many
	wake   chan struct{}
	slots  chan struct{}
	made   chan madeCopies
}

type lateChunk struct {
	h    meta.Hash
	host string // of who wrote it
	try  int
}

type madeCopies struct {
	lateChunk
	l      []meta.Receipt
	failed bool
}

const (
	lateMost  = 500_000 // chunks remembered
	lateTries = 5       // after 1, 2, 4 and 8 seconds
)

func newLate(slots int) late {
	return late{on: map[meta.Hash]bool{}, wake: make(chan struct{}, 1), slots: make(chan struct{}, slots), made: make(chan madeCopies, 1000)}
}

// short takes in chunks that lack copies. It is called while the state is locked.
func (t *term) short(l []meta.Short) {
	t.jobsMu.Lock()
	defer t.jobsMu.Unlock()
	for _, x := range l {
		h := x.Hash
		if _, busy := t.jobs[h]; busy {
			t.jobs[h] = true // whoever has it may have looked before this
			continue
		}
		if len(t.late.on) >= lateMost {
			t.late.missed = true
			continue
		}
		t.jobs[h] = false
		t.late.on[h] = true
		t.late.todo = append(t.late.todo, lateChunk{h: h, host: t.hosts[x.Session]})
	}
	t.wakeLate()
}

func (t *term) wakeLate() {
	select {
	case t.late.wake <- struct{}{}:
	default:
	}
}

func (t *term) isLate(h meta.Hash) bool {
	t.jobsMu.Lock()
	defer t.jobsMu.Unlock()
	return t.late.on[h]
}

// done gives up a chunk that was worked on.
func (t *term) done(h meta.Hash) {
	t.jobsMu.Lock()
	again := t.jobs[h]
	delete(t.jobs, h)
	delete(t.late.on, h)
	scan := t.late.missed && len(t.late.on) == 0
	if scan {
		t.late.missed = false
	}
	t.jobsMu.Unlock()
	if again {
		t.short([]meta.Short{{Hash: h}})
	}
	if scan {
		t.scanSoon()
	}
}

// finishing has the copies made.
func (t *term) finishing() {
	for {
		t.jobsMu.Lock()
		n := min(len(t.late.todo), 256)
		l := append([]lateChunk(nil), t.late.todo[:n]...)
		if t.late.todo = t.late.todo[n:]; len(t.late.todo) == 0 {
			t.late.todo = nil
		}
		t.jobsMu.Unlock()
		if n == 0 {
			select {
			case <-t.late.wake:
				continue
			case <-t.ctx.Done():
				return
			}
		}
		p, err := t.places()
		if err != nil {
			t.log.Warn("making the other copies", "error", err)
			for _, x := range l {
				t.done(x.h)
			}
			continue
		}
		type work struct {
			lateChunk
			c    *meta.Chunk
			need needs
		}
		var todo []work
		t.view(func(v *meta.View) error {
			for _, x := range l {
				w := work{lateChunk: x}
				if c, ok := v.Chunk(x.h); ok && c.Used() {
					w.c, w.need = c, needsOf(v, c)
				}
				todo = append(todo, w)
			}
			return nil
		})
		for _, w := range todo {
			if w.c == nil {
				t.done(w.h)
				continue
			}
			from, to := t.lacks(p, w.c, w.need)
			if len(to) == 0 {
				t.done(w.h) // a server that comes back starts a round
				continue
			}
			select {
			case t.late.slots <- struct{}{}:
			case <-t.ctx.Done():
				return
			}
			t.wg.Go(func() {
				m := t.fetch(p, w.lateChunk, from, to)
				<-t.late.slots
				select {
				case t.late.made <- m:
				case <-t.ctx.Done():
				}
			})
		}
	}
}

// wrote notes where a session's changes come from.
func (t *term) wrote(session uint64, host string) {
	if session == 0 || host == "" {
		return
	}
	t.jobsMu.Lock()
	defer t.jobsMu.Unlock()
	if t.hosts[session] != host {
		if len(t.hosts) >= 10_000 { // nearly all have ended
			clear(t.hosts)
		}
		t.hosts[session] = host
	}
}

// sources puts the servers to fetch from in the order to try: any, but the one
// on the machine that wrote it last. That is busy sending as it is.
func sources(from []meta.Address, host string) {
	rand.Shuffle(len(from), func(i, k int) { from[i], from[k] = from[k], from[i] })
	last := func(a meta.Address) int {
		if h, _, _ := net.SplitHostPort(a.Addr); h == host && host != "" {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(from, func(a, b meta.Address) int { return last(a) - last(b) })
}

func (t *term) fetch(p *place, x lateChunk, from []meta.Address, to []dest) madeCopies {
	m := madeCopies{lateChunk: x}
	sources(from, x.host)
	for _, d := range to {
		s := d.s
		r := &wire.Pull{Epoch: t.epoch, Hash: x.h, From: from}
		r.Soon, r.Disk = true, d.disk
		cp, err := t.pull(s, r, 20*time.Second)
		if err != nil {
			m.failed = true
			if x.try+1 >= lateTries {
				t.log.Warn("making a copy of what was written", "chunk", x.h, "to", s.ID, "error", err)
			}
			continue
		}
		m.l = append(m.l, meta.Receipt{Hash: x.h, Copy: cp})
	}
	return m
}

// recording notes the copies that were made, many in one entry.
func (t *term) recording() {
	for {
		var l []madeCopies
		select {
		case m := <-t.late.made:
			l = append(l, m)
		case <-t.ctx.Done():
			return
		}
		for more := true; more && len(l) < 500; {
			select {
			case m := <-t.late.made:
				l = append(l, m)
			default:
				more = false
			}
		}
		r := &meta.AddCopies{}
		for _, m := range l {
			r.Copies = append(r.Copies, m.l...)
		}
		if len(r.Copies) > 0 {
			if err := t.own(t.ctx, "copies-add", r, nil); err != nil {
				t.log.Warn("recording copies", "copies", len(r.Copies), "error", err)
				t.scanSoon()
			} else {
				t.count(func(s *meta.RepairStatus) { s.CopiesMade += uint64(len(r.Copies)) })
			}
		}
		for _, m := range l {
			if m.failed && m.try+1 < lateTries {
				time.AfterFunc(time.Second<<m.try, func() {
					t.jobsMu.Lock()
					t.late.todo = append(t.late.todo, lateChunk{m.h, m.host, m.try + 1})
					t.wakeLate()
					t.jobsMu.Unlock()
				})
				continue
			}
			t.done(m.h)
		}
	}
}
