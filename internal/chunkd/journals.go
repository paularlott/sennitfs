package chunkd

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/journal"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/room"
	"github.com/paularlott/sennitfs/internal/wire"
)

const (
	journalStep = 1 << 20 // the most that one change can have
	// journalKept is how old one is before the masters are asked whether they know
	// it. Should they still come to know it after that, it is one that nobody was
	// told of, so there is nothing in it.
	journalKept = time.Minute
)

func journalsIn(disk string) string { return filepath.Join(disk, "journals") }

func (s *Server) registerJournals(mux *http.ServeMux) {
	mux.HandleFunc("PUT /chunk/journal/{id}/{n}/{upto}", func(w http.ResponseWriter, r *http.Request) {
		s.busy.Add(1)
		defer s.busy.Add(-1)
		id, ok := meta.ParseJournalID(r.PathValue("id"))
		n, err1 := strconv.ParseUint(r.PathValue("n"), 10, 64)
		upto, err2 := strconv.ParseUint(r.PathValue("upto"), 10, 64)
		if !ok || err1 != nil || err2 != nil {
			wire.Fail(w, &meta.Error{Code: meta.Invalid, Text: "journal"})
			return
		}
		b, err := wire.ReadBody(w, r, journalStep)
		if err == nil {
			err = s.addJournal(id, n, upto, b)
		}
		if err != nil {
			wire.Fail(w, err)
			return
		}
		s.written.Add(uint64(len(b)))
		s.writes.Add(1)
		wire.Answer(w, nil)
	})
	wire.Handle(mux, "/journals", func(_ context.Context, r *wire.Journals) (any, error) {
		if err := s.fence(r.Epoch); err != nil {
			return nil, err
		}
		a := &wire.JournalAnswer{}
		var err error
		switch r.Do {
		case "create":
			err = s.newJournal(r.ID)
		case "seal":
			err = s.inJournals(func(j *journal.Store) (err error) { a.State, err = j.Seal(r.ID); return err })
		case "read":
			err = s.inJournals(func(j *journal.Store) (err error) {
				a.Changes, err = j.Read(r.ID, r.After, journal.ReadSize)
				return err
			})
		case "drop":
			if err = s.inJournals(func(j *journal.Store) error { return j.Drop(r.ID) }); meta.CodeOf(err) == meta.NoEntry {
				err = nil // it was dropped before
			}
		default:
			err = &meta.Error{Code: meta.Invalid, Text: r.Do}
		}
		return a, err
	})
}

// inJournals calls fn with each disk's journals until it is one that has the
// journal. NoEntry says that no disk has it: with one that can't be used that
// isn't known.
func (s *Server) inJournals(fn func(*journal.Store) error) error {
	var unsure error
	for _, d := range s.disks {
		d.mu.RLock()
		if d.st == nil {
			unsure = errNoDisk
			d.mu.RUnlock()
			continue
		}
		err := fn(d.journals)
		d.mu.RUnlock()
		if !errors.Is(err, journal.ErrUnknown) {
			return err
		}
	}
	if unsure != nil {
		return unsure
	}
	return &meta.Error{Code: meta.NoEntry, Text: journal.ErrUnknown.Error()}
}

// addJournal adds a change to a journal, unless the disk is full.
func (s *Server) addJournal(id meta.JournalID, n, upto uint64, b []byte) error {
	err := s.inJournals(func(j *journal.Store) error { return j.Add(id, n, upto, b) })
	if errors.Is(err, chunkstore.ErrFull) || room.Lacks(err) {
		return s.full()
	}
	return err
}

// newJournal makes one on a disk as a chunk would be put on one.
func (s *Server) newJournal(id meta.JournalID) error {
	s.mu.Lock()
	draining := s.draining
	s.mu.Unlock()
	var best *disk
	most, full := 0.0, false
	for _, d := range s.disks {
		d.use(func(st chunkstore.Store) error {
			if st.Stuck() {
				return nil
			}
			u, err := st.Usage()
			if err != nil || slices.Contains(draining, st.ID()) {
				return err
			}
			if err = st.Room(chunkstore.MaxSize); errors.Is(err, chunkstore.ErrFull) {
				full = true // also if compacting would make some, as it has to be done first
			} else if x := score(chunkstore.Sum(id[:]), st.ID(), u.Free); err == nil && x > most {
				best, most = d, x
			}
			return err
		})
	}
	if best == nil && full {
		return s.full()
	}
	if best == nil {
		return errNoDisk
	}
	best.mu.RLock()
	defer best.mu.RUnlock()
	if best.st == nil {
		return errNoDisk
	}
	return best.journals.Create(id)
}

// oldJournals deletes those that the masters don't know, or no more: a master can
// have gone down between making one and noting it, or before it was deleted here.
func (s *Server) oldJournals() {
	for s.sleep(time.Minute) {
		for _, d := range s.disks {
			d.mu.RLock()
			var l []meta.JournalID
			if d.st != nil {
				l = d.journals.Old(time.Now().Add(-journalKept))
			}
			d.mu.RUnlock()
			if len(l) == 0 {
				continue
			}
			ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
			var none []meta.JournalID
			err := s.cfg.Remote.Ask(ctx, "/master/journals", &l, &none)
			cancel()
			if err != nil {
				continue
			}
			for _, id := range none {
				if err := s.inJournals(func(j *journal.Store) error { return j.Drop(id) }); err != nil && meta.CodeOf(err) != meta.NoEntry {
					s.log.Warn("deleting a journal that is over", "error", err)
				}
			}
		}
	}
}
