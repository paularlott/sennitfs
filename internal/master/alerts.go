package master

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/alert"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/wire"
)

// alerts is what a master keeps for telling people what is wrong. The active one
// looks and tells. It gives the others its book after each change that matters,
// so that the next one doesn't say all again.
//
// The book isn't in the log. There it would need a command that older masters
// don't know: they would refuse it, and their state would no longer be the same.
// And what it is for isn't worth a write that waits for a majority: if a copy is
// missed, a message comes twice.
type alerts struct {
	mu   sync.Mutex
	book alert.Book
	of   map[string]other // masters, by name
}

// other is what another master said of itself with its last answer.
type other struct {
	version string
	clockBy int64
}

// watched is what the active master notes for its next look.
type watched struct {
	seen atomic.Pointer[Seen]

	mu       sync.Mutex
	damaged  map[string]*damage // by chunk server
	unmade   map[string]string  // why a bucket has no snapshot
	unsent   map[string]string  // why there is no way to tell, by way
	reported map[meta.Stamp]bool
}

type damage struct {
	n    int
	only bool // of a chunk with no good copy
	last time.Time
}

// Seen is what the active master saw when it looked last. It isn't changed any
// more.
type Seen struct {
	Status  *meta.Status
	Buckets []*meta.Bucket
	At      time.Time
}

// Look returns what this master saw of the cluster lately, nil if it isn't the
// active one, or can't be sure that it still is. That costs nothing.
func (m *Master) Look() *Seen {
	if t := m.term.Load(); t != nil && m.IsActive() {
		return t.watched.seen.Load()
	}
	return nil
}

// IsActive says whether this master takes itself for the active one, and hears from
// a majority.
func (m *Master) IsActive() bool { return m.term.Load() != nil && m.node.Stalled() < 3*time.Second }

// Counts are of what this master did since it was started.
func (m *Master) Counts() (queries, changes uint64) { return m.queries.Load(), m.changes.Load() }

// Well says why this master is of no use now, nil if it is. dead is for what
// won't pass by itself.
func (m *Master) Well() (dead, err error) {
	if err := m.node.Failed(); err != nil {
		return err, err
	}
	if m.IsActive() || m.node.Follows(5*time.Second) {
		return nil, nil
	}
	return nil, errors.New("no active master is known")
}

// ---- the book

func (m *Master) bookFile() string { return filepath.Join(m.cfg.Dir, "alerts") }

// readBook takes the book that was kept here. Without it all is told again, so
// that is no reason not to start.
func (m *Master) readBook() {
	b, err := os.ReadFile(m.bookFile())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var k alert.Book
	if err == nil {
		err = meta.Decode(b, &k)
	}
	if err != nil {
		m.log.Warn("which alerts were told isn't known", "error", err)
		return
	}
	m.alerts.book = k
}

// keepBook is called with alerts.mu held.
func (m *Master) keepBook() []byte {
	b := meta.Encode(&m.alerts.book)
	f := m.bookFile()
	err := os.WriteFile(f+".new", b, 0600)
	if err == nil {
		err = os.Rename(f+".new", f)
	}
	if err != nil {
		m.log.Warn("keeping which alerts were told", "error", err)
	}
	return b
}

// takeBook is asked by the active master, with its book or to have this one's.
func (m *Master) takeBook(q *wire.AlertBook) (*wire.AlertBook, error) {
	var k alert.Book
	if q.Book != nil {
		if err := meta.Decode(q.Book, &k); err != nil {
			return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
		}
	}
	r := &wire.AlertBook{Version: version.Version, Now: time.Now().UnixNano()}
	m.alerts.mu.Lock()
	defer m.alerts.mu.Unlock()
	if q.Book == nil {
		r.Book = meta.Encode(&m.alerts.book)
	} else if k.Newer(&m.alerts.book) {
		m.alerts.book = k
		m.keepBook()
	}
	return r, nil
}

// askBook sends the book to another master, or with none asks for its own.
func (m *Master) askBook(p wire.Peer, book []byte) (*alert.Book, error) {
	ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
	defer cancel()
	var r wire.AlertBook
	sent := time.Now()
	if err := m.cfg.Caller.Call(ctx, p.Addr, "/master/alerts", &wire.AlertBook{Book: book}, &r); err != nil {
		return nil, err
	}
	// Its clock was read about halfway.
	half := sent.Add(time.Since(sent) / 2).UnixNano()
	m.alerts.mu.Lock()
	defer m.alerts.mu.Unlock()
	if m.alerts.of == nil {
		m.alerts.of = map[string]other{}
	}
	m.alerts.of[p.ID] = other{r.Version, r.Now - half}
	k := &alert.Book{}
	if r.Book == nil {
		return k, nil
	}
	return k, meta.Decode(r.Book, k)
}

// others are the other masters.
func (m *Master) others() []wire.Peer {
	return slices.DeleteFunc(slices.Clone(m.masters().Masters), func(p wire.Peer) bool { return p.ID == m.cfg.ID })
}

// share gives the others the book. It waits for none of them.
func (m *Master) share(book []byte) {
	for _, p := range m.others() {
		m.wg.Go(func() { m.askBook(p, book) }) // one that can't be reached gets it later
	}
}

// mine says whether the book is still this one's to write in. Another master may
// have taken over and sent its own. It is called with alerts.mu held.
func (t *term) mine() bool { return t.m.alerts.book.Epoch == t.epoch }

// changed is called with alerts.mu held, after the book was changed.
func (t *term) changed() {
	t.m.alerts.book.Seq++
	t.m.share(t.m.keepBook())
}

// ---- looking

func (t *term) alerting() {
	// The newest book there is goes on.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var newest *alert.Book
	for _, p := range t.m.others() {
		wg.Go(func() {
			k, err := t.m.askBook(p, nil)
			mu.Lock()
			defer mu.Unlock()
			if err == nil && (newest == nil || k.Newer(newest)) {
				newest = k
			}
		})
	}
	wg.Wait()
	a, times := &t.m.alerts, t.m.cfg.Alerts.Times
	a.mu.Lock()
	if newest != nil && newest.Newer(&a.book) {
		a.book = *newest
	}
	if a.book.Epoch < t.epoch {
		a.book.Epoch, a.book.Seq = t.epoch, 0
		t.changed()
	}
	a.mu.Unlock()

	// Until chunk servers had time to say hello, all seem to be down.
	if !sleep(t.ctx, t.m.cfg.Timing.Up) {
		return
	}
	for _, w := range t.m.cfg.Alerts.Ways {
		t.wg.Go(func() { t.telling(w) })
	}
	shared := time.Now()
	for {
		if t.look() {
			shared = time.Now()
		} else if time.Since(shared) > time.Minute {
			// For who was away, and to compare clocks.
			a.mu.Lock()
			t.m.share(meta.Encode(&a.book))
			a.mu.Unlock()
			shared = time.Now()
		}
		if !sleep(t.ctx, times.Every) {
			return
		}
	}
}

// look sees what is wrong now, and says whether the book was changed.
func (t *term) look() bool {
	if t.m.node.Stalled() > 3*time.Second {
		return false // this one may have been replaced, and only sees less and less
	}
	s, err := t.status()
	if err != nil {
		t.log.Warn("looking for what is wrong", "error", err)
		return false
	}
	var buckets []*meta.Bucket
	var log int64
	if err := t.view(func(v *meta.View) error { buckets, log = v.Buckets(), logNow(v); return nil }); err != nil {
		t.log.Warn("looking for what is wrong", "error", err)
		return false
	}
	now := time.Now()
	_, zone := now.Zone()
	l := alert.Check(s, buckets, t.m.cfg.Alerts.Limits, log, zone)
	t.watched.add(l, now)

	a := &t.m.alerts
	a.mu.Lock()
	if !t.mine() {
		a.mu.Unlock()
		return false
	}
	events, changed := a.book.Take(l, now.UnixNano(), t.m.cfg.Alerts.Times)
	if changed {
		t.changed()
	}
	s.Alerts, s.AlertsAt = a.book.List(), now.UnixNano()
	for _, e := range events {
		if e.Over {
			t.log.Info("an alert is over", "key", e.Key, "text", e.Text)
		} else {
			t.log.Warn("alert", "key", e.Key, "text", e.Text)
		}
	}
	a.mu.Unlock()
	t.watched.seen.Store(&Seen{Status: s, Buckets: buckets, At: now})
	return changed
}

// told fills in what is known of alerts, for who asks how all is.
func (t *term) told(s *meta.Status) {
	if x := t.watched.seen.Load(); x != nil {
		s.Alerts, s.AlertsAt = x.Status.Alerts, x.Status.AlertsAt
	}
	a := &t.m.alerts
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range s.Masters {
		x := &s.Masters[i]
		if x.ID == t.m.cfg.ID {
			x.Version = version.Version
		} else if o, ok := a.of[x.ID]; ok && x.Reachable {
			x.Version, x.ClockBy = o.version, o.clockBy
		}
	}
}

// foundDamage notes a damaged copy, once.
func (t *term) foundDamage(c meta.Copy, only bool) {
	w := &t.watched
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.reported[c.Stamp] {
		return
	}
	if len(w.reported) >= 100_000 || w.reported == nil {
		w.reported = map[meta.Stamp]bool{}
	}
	w.reported[c.Stamp] = true
	if w.damaged == nil {
		w.damaged = map[string]*damage{}
	}
	d := w.damaged[c.Server]
	if d == nil || time.Since(d.last) > damageFor {
		d = &damage{}
		w.damaged[c.Server] = d
	}
	d.n++
	d.only, d.last = d.only || only, time.Now()
	t.count(func(s *meta.RepairStatus) { s.Damaged++ })
}

// damageFor is how long damaged copies are an alert after the last was found.
const damageFor = 24 * time.Hour

// madeSnapshot notes how making a scheduled snapshot went.
func (t *term) madeSnapshot(bucket string, err error) { t.watched.note(&t.watched.unmade, bucket, err) }

func (w *watched) note(m *map[string]string, what string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil {
		delete(*m, what)
		return
	}
	if *m == nil {
		*m = map[string]string{}
	}
	(*m)[what] = alert.Hide(err).Error()
}

// add enters what can't be seen from the status.
func (w *watched) add(l *alert.Look, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, f := range l.Found {
		for b, why := range w.unmade {
			if f.Key == meta.Named(alert.Snapshot, b) {
				l.Found[i].Text = fmt.Sprintf("The scheduled snapshot of bucket %s can't be made: %s.", b, why)
			}
		}
	}
	for id, d := range w.damaged {
		if now.Sub(d.last) > damageFor {
			delete(w.damaged, id)
			continue
		}
		x := alert.Found{Key: meta.Named(alert.Damaged, id), Kind: alert.Damaged, Level: meta.AlertWarn, Until: d.last.Add(damageFor).UnixNano(),
			Text: fmt.Sprintf("Damaged copies of chunks were found on chunk server %s and are replaced: %d within a day. Its disk may be failing.", id, d.n)}
		if d.only {
			x.Level = meta.AlertBad
			x.Text = fmt.Sprintf("Damaged copies of chunks were found on chunk server %s, also of chunks that no good copy is known of: %d within a day.", id, d.n)
		}
		l.Found = append(l.Found, x)
	}
	for way, why := range w.unsent {
		l.Found = append(l.Found, alert.Found{Key: meta.Named(alert.Sending, way), Kind: alert.Sending, Level: meta.AlertWarn,
			Text: fmt.Sprintf("Messages about problems can't be sent by %s: %s.", way, why)})
	}
}

// ---- telling

// telling sends messages one way, while this master is the active one.
func (t *term) telling(w alert.Way) {
	a, times := &t.m.alerts, t.m.cfg.Alerts.Times
	tick := min(times.Every, 5*time.Second)
	failed := 0
	for wait := tick; sleep(t.ctx, wait); {
		wait = tick
		var msg *alert.Message
		a.mu.Lock()
		if t.mine() {
			msg = a.book.For(w.Name(), time.Now().UnixNano(), times)
		}
		a.mu.Unlock()
		if msg == nil {
			continue
		}
		msg.From = t.m.cfg.ID
		// Only one that a majority still takes for the active one may say it.
		ctx, cancel := context.WithTimeout(t.ctx, 5*time.Second)
		err := t.m.node.ReadBarrier(ctx)
		cancel()
		if err != nil {
			continue
		}
		ctx, cancel = context.WithTimeout(t.ctx, time.Minute)
		err = w.Send(ctx, msg)
		cancel()
		if err != nil {
			if t.ctx.Err() != nil {
				return
			}
			wait = min(times.Retry<<min(failed, 10), max(15*time.Minute, times.Retry))
			failed++
			t.watched.note(&t.watched.unsent, w.Name(), err)
			t.log.Warn("telling of alerts", "by", w.Name(), "error", err, "again_in", wait)
			continue
		}
		failed = 0
		t.watched.note(&t.watched.unsent, w.Name(), nil)
		t.log.Info("told of alerts", "by", w.Name(), "new", len(msg.New), "over", len(msg.Over), "still", len(msg.Still))
		a.mu.Lock()
		if t.mine() {
			a.book.Sent(w.Name(), msg, time.Now().UnixNano())
			t.changed()
		}
		a.mu.Unlock()
	}
}

// testAlerts sends a test message from this master in every way it has.
func (m *Master) testAlerts(ctx context.Context) *wire.AlertTested {
	r := &wire.AlertTested{Master: m.cfg.ID}
	msg := &alert.Message{From: m.cfg.ID, At: time.Now().UnixNano(), Test: true}
	for _, w := range m.cfg.Alerts.Ways {
		x := wire.AlertWay{Name: w.Name()}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		if err := w.Send(ctx, msg); err != nil {
			x.Error = err.Error()
		}
		cancel()
		r.Ways = append(r.Ways, x)
	}
	return r
}
