package master

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/paularlott/sennitfs/internal/logstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
)

// before is where the data goes that a master had when it was promoted.
const before = ".before-promote"

// A Promotion makes a master that is left the only one, when the others are gone
// and so none can be active. It is a rescue, with the master's own data instead of
// a copy: see "Starting again from a copy" in docs/design.md. All is made beside
// what the master has, and only Do puts it in its place.
type Promotion struct {
	Others []mlog.Member // who the other masters were
	At     time.Time     // of the last change it has
	Files  int64         // about
	// Lacks is what it may have forgotten: "" nothing, "tail" the last moment
	// before the machine lost power, "data" more than that.
	Lacks string

	dir, tmp string
}

// All says whether it has each change that was ever acknowledged: with one other
// master it takes both for that. Of more, others can have done it without this one.
func (p *Promotion) All() bool { return len(p.Others) == 1 && p.Lacks == "" }

// Promote prepares it for the master id with its data in dir, which isn't running.
func Promote(dir, id, addr string, log *slog.Logger) (_ *Promotion, err error) {
	if has, err := HasData(dir); err != nil {
		return nil, err
	} else if !has {
		return nil, fmt.Errorf("there is no data of a master in %s", dir)
	}
	if _, err := os.Stat(dir + before); err == nil {
		return nil, fmt.Errorf("%s is there from an earlier time. Move it away, or delete it if all is well since", dir+before)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	p := &Promotion{dir: dir, tmp: dir + ".promote"}
	if err := os.RemoveAll(p.tmp); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			p.Drop()
		}
	}()
	old, err := logstore.Open(filepath.Join(dir, "log"), logstore.Options{Logger: log})
	if err != nil {
		return nil, fmt.Errorf("opening the log: %w", err)
	}
	defer old.Close()
	had, exists, err := old.Load()
	if err != nil {
		return nil, err
	} else if !exists {
		return nil, errors.New("this master has no data yet")
	}
	if had.Recovering {
		if p.Lacks = "data"; had.Tail {
			p.Lacks = "tail"
		}
	}
	state, err := copyState(filepath.Join(dir, "state"), filepath.Join(p.tmp, "state"), log)
	if err != nil {
		return nil, err
	}
	at, hard, err := p.finish(state, old, had, id, addr)
	if err = errors.Join(err, state.Close()); err != nil {
		return nil, err
	}
	return p, newLog(filepath.Join(p.tmp, "log"), at, hard, log)
}

// finish brings the state up to the end of the log and makes it a new cluster's.
func (p *Promotion) finish(s *meta.State, old mlog.Storage, had mlog.HardState, id, addr string) (at mlog.Position, hs mlog.HardState, err error) {
	if err = mlog.Finish(old, s); err != nil {
		return at, hs, err
	}
	_, set, err := s.Set()
	if err != nil {
		return at, hs, err
	}
	l, err := mlog.MembersOf(set, had)
	if err != nil {
		return at, hs, err
	}
	me := func(m mlog.Member) bool { return m.ID == id && (!had.Numbered || m.Number == had.Number) }
	if !slices.ContainsFunc(l, me) {
		return at, hs, fmt.Errorf("%s isn't one of the cluster's masters as far as its data says, so that may be old", id)
	}
	if p.Others = slices.DeleteFunc(l, me); len(p.Others) == 0 {
		return at, hs, fmt.Errorf("%s is the only master already: just start it", id)
	}
	if err = s.View(func(v *meta.View) error {
		p.At = time.Unix(0, v.Info().Now)
		for _, b := range v.Buckets() {
			p.Files += b.Files
		}
		return nil
	}); err != nil {
		return at, hs, err
	}
	now := time.Now().UnixNano()
	return s.Rescue(now, now, id, addr)
}

// Do puts it in place. What the master had stays beside it, and it returns where.
func (p *Promotion) Do() (old string, err error) {
	old = p.dir + before
	if err := os.Rename(p.dir, old); err != nil {
		return "", err
	}
	if err := os.Rename(p.tmp, p.dir); err != nil {
		return "", errors.Join(err, os.Rename(old, p.dir))
	}
	return old, meta.SyncDir(filepath.Dir(p.dir))
}

// Drop forgets what was prepared. After Do it does nothing.
func (p *Promotion) Drop() { os.RemoveAll(p.tmp) }

// copyState makes another state with what the one in a directory has.
func copyState(from, to string, log *slog.Logger) (_ *meta.State, err error) {
	a, err := meta.Open(from, 0, log)
	if err != nil {
		return nil, fmt.Errorf("opening the state: %w", err)
	}
	defer a.Close()
	b, err := meta.Open(to, 0, log)
	if err != nil {
		return nil, err
	}
	if a.Applied().Index == 0 {
		return b, nil
	}
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { defer close(done); w.CloseWithError(a.Snapshot(w)) }()
	err = b.Restore(r)
	r.Close()
	<-done // before a is closed
	if err != nil {
		return nil, errors.Join(err, b.Close())
	}
	return b, nil
}
