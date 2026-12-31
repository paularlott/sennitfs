package alert

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Times are how long things last until something is done.
type Times struct {
	Every  time.Duration // between two looks (10s)
	Down   time.Duration // a master, chunk server or disk is down, before that is told (2m)
	Copies time.Duration // chunks have too few copies (30m)
	Full   time.Duration // something is nearly full (10m)
	Late   time.Duration // a scheduled snapshot isn't made (15m)
	Differ time.Duration // versions differ (1h)
	Odd    time.Duration // clocks differ, files are stuck (5m)
	Over   time.Duration // it isn't so any more, before it is over (5m)
	Gather time.Duration // from the first thing to tell until a message is sent (30s)
	Remind time.Duration // of what goes on (24h)
	Retry  time.Duration // after a message wasn't sent, longer each time (10s)
}

func (t *Times) defaults() {
	for _, x := range []struct {
		p *time.Duration
		v time.Duration
	}{{&t.Every, 10 * time.Second}, {&t.Down, 2 * time.Minute}, {&t.Copies, 30 * time.Minute}, {&t.Full, 10 * time.Minute}, {&t.Late, 15 * time.Minute},
		{&t.Differ, time.Hour}, {&t.Odd, 5 * time.Minute}, {&t.Over, 5 * time.Minute}, {&t.Gather, 30 * time.Second}, {&t.Remind, 24 * time.Hour}, {&t.Retry, 10 * time.Second}} {
		if *x.p <= 0 {
			*x.p = x.v
		}
	}
}

func (t *Times) of(kind string) time.Duration {
	switch kind {
	case Master, Server, Disk, Full:
		return t.Down
	case Copies, Sending:
		return t.Copies
	case DiskFull, MasterFull, Space, Quota:
		return t.Full
	case Snapshot:
		return t.Late
	case Version:
		return t.Differ
	case Clock, Stuck:
		return t.Odd
	}
	return 0 // lost and damaged chunks
}

// quiet is how long something over is remembered: when it comes back within that
// time, it has to be gone for twice as long as before to be over.
const quiet = time.Hour

// Entry is one thing that is or was wrong. All times are in Unix ns.
type Entry struct {
	Key, Kind, Level, Text string
	Since                  int64            // when it was found first
	Raised                 int64            // since when it is an alert, 0 before
	Gone                   int64            // since when it isn't found any more, 0 if it is
	Over                   int64            // when it was taken for over, 0 before
	Until                  int64            // it isn't over before
	Again                  int              // how often it came back
	Told                   map[string]*Told // by way of telling
}

// Told is what was said of an entry in one way.
type Told struct {
	At    int64 // last
	Level string
	Over  bool
}

// Book is what the active master knows of what is wrong and who was told. The
// other masters have a copy, for when one of them takes over. It isn't safe for
// use by several goroutines.
type Book struct {
	Epoch, Seq uint64 // of the master that wrote it, and how often
	Entries    map[string]*Entry
}

// Newer says whether a book is newer than another.
func (b *Book) Newer(than *Book) bool {
	return cmp.Or(cmp.Compare(b.Epoch, than.Epoch), cmp.Compare(b.Seq, than.Seq)) > 0
}

// Event is what became of an entry.
type Event struct {
	*Entry
	Over bool
}

// Take enters what a look found. It returns what began and what is over now, and
// whether anything changed that is worth keeping.
func (b *Book) Take(l *Look, now int64, t Times) (events []Event, changed bool) {
	t.defaults()
	if b.Entries == nil {
		b.Entries = map[string]*Entry{}
	}
	found := map[string]bool{}
	for _, f := range l.Found {
		found[f.Key] = true
		e := b.Entries[f.Key]
		if e == nil {
			e = &Entry{Key: f.Key, Kind: f.Kind, Since: now}
			b.Entries[f.Key], changed = e, true
		}
		if e.Over != 0 {
			// Who was told that it is over is told anew. Who wasn't needn't know that
			// it was away.
			for k, x := range e.Told {
				if x.Over {
					delete(e.Told, k)
				}
			}
			e.Since, e.Raised, e.Over = now, 0, 0
			e.Again++
			changed = true
		}
		changed = changed || e.Gone != 0 || e.Level != f.Level
		e.Level, e.Text, e.Gone, e.Until = f.Level, f.Text, 0, max(e.Until, f.Until)
		if e.Raised == 0 && now-e.Since >= int64(t.of(e.Kind)) {
			e.Raised, changed = now, true
			events = append(events, Event{e, false})
		}
	}
	for k, e := range b.Entries {
		if found[k] || l.unknown(k) || e.Until > now && e.Over == 0 {
			continue
		}
		if e.Gone == 0 {
			e.Gone, changed = now, true
		}
		gone := time.Duration(now - e.Gone)
		// More patience with what comes and goes.
		wait := min(t.Over<<min(e.Again, 10), max(quiet, t.Over))
		switch {
		case e.Raised == 0:
			if gone < min(wait, t.of(e.Kind)) {
				break
			}
			if changed = true; e.owed() { // from the time before
				e.Raised, e.Over = e.Since, now
			} else {
				delete(b.Entries, k)
			}
		case e.Over == 0:
			if gone >= wait {
				e.Over, changed = now, true
				events = append(events, Event{e, true})
			}
		case time.Duration(now-e.Over) >= max(quiet, t.Over) && !e.owed() || time.Duration(now-e.Over) >= 7*24*time.Hour:
			delete(b.Entries, k)
			changed = true
		}
	}
	slices.SortFunc(events, func(a, b Event) int { return strings.Compare(a.Key, b.Key) })
	return events, changed
}

// owed says whether somebody was told that it began and not that it is over.
func (e *Entry) owed() bool {
	for _, x := range e.Told {
		if !x.Over {
			return true
		}
	}
	return false
}

// List has what is wrong now, the worst first, and what may still pass.
func (b *Book) List() (l []meta.Alert) {
	for _, e := range b.Entries {
		if e.Over == 0 {
			l = append(l, meta.Alert{Key: e.Key, Kind: e.Kind, Level: e.Level, Text: e.Text, Since: e.Since, Raised: e.Raised, Ending: e.Gone != 0})
		}
	}
	slices.SortFunc(l, func(a, b meta.Alert) int {
		return cmp.Or(strings.Compare(a.Level, b.Level), cmp.Compare(a.Since, b.Since), strings.Compare(a.Key, b.Key))
	})
	return l
}

// For is the message to send in one way now, nil if there is nothing to say.
func (b *Book) For(way string, now int64, t Times) *Message {
	t.defaults()
	m := &Message{At: now}
	first, remind := now, false
	for _, e := range b.Entries {
		told := e.Told[way]
		switch {
		case e.Raised == 0 || e.Kind == Sending && e.Key == meta.Named(Sending, way):
			// Of what can't be sent in a way, that way isn't the one to tell.
		case e.Over != 0:
			if told != nil && !told.Over {
				m.Over, first = append(m.Over, *e), min(first, e.Over)
			}
		case told == nil:
			m.New, first = append(m.New, *e), min(first, e.Raised)
		case told.Level == meta.AlertWarn && e.Level == meta.AlertBad:
			m.New, first = append(m.New, *e), 0 // it got worse, and is told at once
		default:
			m.Still = append(m.Still, *e)
			// What seems to be over is waited for.
			remind = remind || e.Gone == 0 && now-told.At >= int64(t.Remind)
		}
	}
	if len(m.New)+len(m.Over) == 0 && !remind || len(m.New)+len(m.Over) > 0 && now-first < int64(t.Gather) {
		return nil
	}
	for _, l := range [][]Entry{m.New, m.Over, m.Still} {
		slices.SortFunc(l, func(a, b Entry) int {
			return cmp.Or(strings.Compare(a.Level, b.Level), cmp.Compare(a.Since, b.Since), strings.Compare(a.Key, b.Key))
		})
	}
	return m
}

// Sent notes that a message was sent.
func (b *Book) Sent(way string, m *Message, now int64) {
	note := func(l []Entry, over bool) {
		for _, x := range l {
			// It may have come back since the message was made: then what was said
			// that it is over is right, and what is so now is new.
			if e := b.Entries[x.Key]; e != nil {
				if over && e.Over == 0 {
					delete(e.Told, way)
					continue
				}
				if e.Told == nil {
					e.Told = map[string]*Told{}
				}
				e.Told[way] = &Told{At: now, Level: x.Level, Over: over}
			}
		}
	}
	note(m.New, false)
	note(m.Still, false)
	note(m.Over, true)
}
