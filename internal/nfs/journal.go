package nfs

import (
	"context"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A program that keeps changing a file in small steps, and has each made safe, is
// told so once the step is in the file's journal: see docs/journals.md. What it
// wrote stays here as well, and is saved in the background as if nobody had asked.
//
// Of a file's data the first is in the journal, up to some place, and the rest
// isn't: each change that is added has all that was written before it.

const (
	journalStep  = 64 << 10        // more at once is saved the usual way
	journalAfter = 3               // steps within journalSpan before a file gets one
	journalSpan  = 2 * time.Second //
	journalIdle  = 5 * time.Second // without a step it is given up
	journalMost  = time.Minute     // see journalWait
)

// journalWait is how long a file waits for its next one, once it was taken away:
// twice as long each time, up to journalMost.
var journalWait = 2 * time.Second

// journalHold is how long what is in a journal waits to be saved. It is safe
// already, and each save writes whole pieces anew: the more changes one has, the
// less is written to the disks. All of it is in memory here, and at the chunk
// servers up to their limit for a journal, which is journalSize and what comes
// while that is saved.
var journalHold = 15 * time.Second

const journalSize = 48 << 20

// journaled is what a file has for that. All but adding is under store.mu.
type journaled struct {
	adding chan struct{}   // held to add
	j      *client.Journal // nil for none
	opened time.Time
	// over is set when nothing more may be added. The next save, which still is by
	// the journal, is then its end.
	over bool
	// doubt is set when it may have been taken away, unnoticed. Then what is held
	// doesn't count before the next save, which finds out. Adding goes on: that is
	// refused if it was.
	doubt uint64
	base  uint64    // how much of what was ever written, in spans, is no longer here
	upto  uint64    // what is in the journal, counted the same way
	loose time.Time // when the first came that isn't in the journal, if there is any

	steps  int // since first
	first  time.Time
	step   time.Time // the last
	wait   time.Duration
	not    time.Time // no journal before
	sealed uint64    // what is known to be taken away: any that was made before this entry of the log
}

// Sealed is to be called when a journal was taken away, and Doubt when any may have
// been. What was in it isn't this server's to save any more: others may have
// changed the file since. They can't wait for store.mu, so it is noted for who has
// that next.
func (s *store) Sealed(ino, at uint64) {
	s.sealMu.Lock()
	defer s.sealMu.Unlock()
	if s.seals == nil {
		s.seals = map[uint64]uint64{}
	}
	s.seals[ino] = max(at, s.seals[ino])
	s.news.Store(true)
}

func (s *store) Doubt() {
	s.sealMu.Lock()
	defer s.sealMu.Unlock()
	s.doubts++
	s.news.Store(true)
}

// lock takes s.mu, and does what Sealed and Doubt noted.
func (s *store) lock() {
	s.mu.Lock()
	if !s.news.Load() {
		return
	}
	s.sealMu.Lock()
	seals, doubt := s.seals, s.doubts != s.doubted
	s.seals, s.doubted = nil, s.doubts
	s.news.Store(false)
	s.sealMu.Unlock()
	for ino, at := range seals {
		if f := s.files[ino]; f != nil {
			if f.jn.sealed = max(f.jn.sealed, at); f.jn.j != nil && f.jn.j.At < at {
				s.taken(f)
			}
		}
	}
	if doubt {
		for _, f := range s.files {
			if f.jn.j != nil {
				f.jn.doubt, f.retry = s.doubted, time.Time{}
			}
		}
	}
}

// taken forgets a file's journal, which was taken into the file, with what was in
// it. s.mu is held.
func (s *store) taken(f *file) {
	s.trim(f, f.jn.upto)
	f.jn.j, f.jn.over, f.jn.doubt = nil, false, 0
	s.later(f)
}

// later has a file wait before it gets the next journal. s.mu is held.
func (s *store) later(f *file) {
	if f.jn.wait = min(2*f.jn.wait, journalMost); f.jn.wait == 0 || time.Since(f.jn.opened) > journalMost {
		f.jn.wait = journalWait
	}
	f.jn.not, f.jn.steps = time.Now().Add(f.jn.wait), 0
}

// trim forgets a file's data up to a place. s.mu is held.
func (s *store) trim(f *file, upto uint64) {
	n := int64(0)
	for ; f.jn.base < upto && len(f.saving) > 0; f.jn.base++ {
		n += int64(len(f.saving[0].Data))
		f.saveN -= int64(len(f.saving[0].Data))
		f.saving = f.saving[1:] // a save may still be reading the one taken out
	}
	for ; f.jn.base < upto && len(f.spans) > 0; f.jn.base++ {
		n += int64(len(f.spans[0].Data))
		f.bytes -= int64(len(f.spans[0].Data))
		f.spans[0] = client.Span{} // or its data stays in memory
		f.spans = f.spans[1:]
	}
	f.removed()
	s.freed(n)
}

// journal has all that was written to a file before the call in its journal when
// it returns true. If not, it is to be saved.
func (s *store) journal(ctx context.Context, f *file) bool {
	if !s.journals || !s.c.CanJournal() {
		return false
	}
	select {
	case f.jn.adding <- struct{}{}:
		defer func() { <-f.jn.adding }()
	case <-ctx.Done():
		return false
	}
	s.lock()
	if f.jn.j == nil && !s.openJournal(ctx, f) || f.jn.over || f.lost || f.draft || f.attrs != nil || f.savingAttrs != nil {
		s.mu.Unlock()
		return false
	}
	j := f.jn.j
	from := max(f.jn.upto, f.jn.base) - f.jn.base
	upto := f.jn.base + uint64(len(f.saving)+len(f.spans))
	var l []client.Span
	n := 0
	for k := from; k < uint64(len(f.saving)+len(f.spans)); k++ {
		x := f.nth(int(k))
		l, n = append(l, x), n+len(x.Data)
	}
	if len(l) == 0 || n > journalStep {
		s.mu.Unlock()
		return len(l) == 0
	}
	// From here on every save has this change, and says so.
	num, mtime := j.Next(), f.mtime.UnixNano()
	began := time.Now()
	f.jn.step = began
	s.mu.Unlock()

	err := j.Add(ctx, num, mtime, l)
	s.lock()
	defer s.mu.Unlock()
	if err != nil {
		s.log.Info("a file's journal is given up", "file", f.ino, "error", err)
		if f.jn.j == j {
			f.jn.over = true
			s.later(f)
		}
		return false
	}
	// It is in the journal. If that was taken away meanwhile, or ended with a save,
	// it is in the file, or will be before anybody sees that. But then it may also
	// be on its way there once more, without a journal. That has to be over before
	// others may change the file, so the caller has to wait for it.
	f.jn.upto = max(f.jn.upto, upto)
	f.jn.loose = began // what is not came later
	if f.jn.j != j {
		s.trim(f, upto)
		return false
	}
	return true
}

// safe has all that was written to a file be where others find it: in its journal,
// if it has one, or saved. Nobody else sees a file before its journal is taken in.
func (s *store) safe(ino uint64) error {
	s.lock()
	f := s.files[ino]
	has := f != nil && f.jn.j != nil
	s.mu.Unlock()
	if has {
		f = s.use(ino)
		defer s.unuse(f)
		if s.journal(s.ctx, f) {
			return nil
		}
	}
	return s.flushFile(ino)
}

// openJournal gets a file one, if it is time for that. s.mu is held, but not
// while it waits.
func (s *store) openJournal(ctx context.Context, f *file) bool {
	now := time.Now()
	// What is in a journal needs room once more when it goes into the file.
	if !f.dirty() || f.bytes+f.saveN > journalStep || f.draft || s.c.Tight() {
		return false
	}
	if now.Sub(f.jn.first) > journalSpan {
		f.jn.first, f.jn.steps = now, 0
	}
	if f.jn.steps++; f.jn.steps < journalAfter || now.Before(f.jn.not) {
		return false
	}
	// A save that began without a journal must not come after what is in one.
	select {
	case f.busy <- struct{}{}:
	default:
		return false
	}
	defer func() { <-f.busy }()
	s.sealMu.Lock()
	doubts := s.doubts
	s.sealMu.Unlock()
	s.mu.Unlock()
	j, err := s.c.OpenJournal(ctx, f.ino)
	s.lock()
	f.jn.opened = time.Now()
	if err != nil {
		s.log.Debug("no journal for a file", "file", f.ino, "error", err)
		s.later(f)
		if meta.CodeOf(err) == meta.Invalid {
			f.jn.not = time.Now().Add(journalMost)
		}
		return false
	}
	s.sealMu.Lock()
	doubts = s.doubts - doubts
	s.sealMu.Unlock()
	if f.jn.sealed > j.At || doubts > 0 {
		s.later(f)
		go j.Close(s.ctx)
		return false
	}
	f.jn.j, f.jn.over, f.jn.doubt, f.jn.upto, f.jn.step, f.jn.loose = j, false, 0, f.jn.base, time.Now(), f.since
	return true
}

// allIn says whether all that is held of a file is in its journal.
func (f *file) allIn() bool { return f.jn.upto >= f.jn.base+uint64(len(f.saving)+len(f.spans)) }

// due says whether what is held of a file is to be saved now. s.mu is held.
func (s *store) due(f *file, now time.Time) bool {
	if f.jn.doubt > 0 || s.total > s.max/2 {
		return true
	}
	if f.jn.j == nil || f.jn.over {
		return now.Sub(f.since) >= saveAfter || f.bytes >= saveSize
	}
	return now.Sub(f.since) >= journalHold || f.bytes >= journalSize || now.Sub(f.jn.step) >= journalIdle || !f.allIn() && now.Sub(f.jn.loose) >= saveAfter
}

// endJournal has the next save of a file be the last by its journal. s.mu is held.
func (f *file) endJournal() { f.jn.over = f.jn.j != nil }

// sure returns once what is held of a file still counts. Without a lease it may
// be that its journal was taken away, and others changed the file since.
func (s *store) sure(ino uint64) error {
	s.lock()
	f := s.files[ino]
	doubt := f != nil && f.jn.j != nil && f.dirty() && (f.jn.doubt > 0 || !s.c.Leased())
	s.mu.Unlock()
	if !doubt {
		return nil
	}
	_, err := s.commit(s.ctx, ino)
	return err
}
