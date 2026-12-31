package journal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// Servers are the chunk servers, as the active master reaches them.
type Servers interface {
	Create(ctx context.Context, server string, id meta.JournalID) error
	// Seal and Read return ErrUnknown when the server has all its disks and no
	// such journal.
	Seal(ctx context.Context, server string, id meta.JournalID) (State, error)
	Read(ctx context.Context, server string, id meta.JournalID, after uint64) ([]Change, error)
	Drop(ctx context.Context, server string, id meta.JournalID) error
}

// Keeper takes journals into their files. There is one at the active master.
type Keeper struct {
	State   *meta.State
	Servers Servers
	Log     *slog.Logger
	// Choose returns the chunk servers for a journal of a file in a bucket, as many
	// as a write there has to be on, each on another machine.
	Choose func(ctx context.Context, bucket uint32) ([]string, error)
	// Do adds an entry of the master's own to the log.
	Do func(ctx context.Context, op string, body, out any) error
	// Client is for changing files as any other would.
	Client func() *client.Client
	// Gone says that a chunk server has been away for so long that it isn't
	// waited for.
	Gone func(server string) bool
	// Leave says that nothing more should be put on a chunk server.
	Leave func(server string) bool

	mu    sync.Mutex
	busy  map[uint64]*job
	stuck map[uint64]stuck
}

type stuck struct {
	since time.Time
	err   error
}

type job struct {
	done chan struct{}
	err  error
}

const (
	oneCall  = 3 * time.Second
	atOnce   = 8 << 20 // of a journal, put in the file by one save
	lookEach = time.Second
	perJob   = 2 * time.Minute
)

// ReadSize is about how much Servers.Read returns at once.
const ReadSize = 1 << 20

// Prepare is for "journal-open" before it is put in the log. It fills in what the
// master decides, and makes the journal on the chunk servers. After the change
// done is to be called with its answer.
func (k *Keeper) Prepare(ctx context.Context, c *meta.Command) (_ *meta.Command, done func(*meta.Reply), err error) {
	var r meta.OpenJournal
	if err := meta.Decode(c.Body, &r); err != nil {
		return nil, nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
	}
	var i *meta.Inode
	if err := k.State.View(func(v *meta.View) (err error) { i, err = v.Inode(r.Ino); return err }); err != nil {
		return nil, nil, err
	}
	r.ID = meta.NewJournalID()
	if r.Servers, err = k.Choose(ctx, i.Bucket); err != nil {
		return nil, nil, err
	}
	drop := func() { k.drop(r.Servers, r.ID) }
	err = k.all(r.Servers, func(s string) error {
		ctx, cancel := context.WithTimeout(ctx, oneCall)
		defer cancel()
		return k.Servers.Create(ctx, s, r.ID)
	})
	if err != nil {
		go drop()
		if meta.CodeOf(err) == meta.Full {
			return nil, nil, err
		}
		return nil, nil, &meta.Error{Code: meta.Unavailable, Text: "making a journal: " + err.Error()}
	}
	x := *c
	x.Body = meta.Encode(&r)
	return &x, func(a *meta.Reply) {
		var o meta.JournalOpened
		// Without an answer it isn't known whether it counts. If it doesn't, the
		// chunk servers find out by asking.
		if a != nil && (a.Err != nil || meta.Decode(a.Body, &o) == nil && o.ID != r.ID) {
			go drop()
		}
	}, nil
}

func (k *Keeper) all(l []string, fn func(string) error) error {
	errs := make([]error, len(l))
	var wg sync.WaitGroup
	for n, s := range l {
		wg.Go(func() {
			if err := fn(s); err != nil {
				errs[n] = fmt.Errorf("%s: %w", s, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (k *Keeper) drop(servers []string, id meta.JournalID) {
	k.all(servers, func(s string) error {
		ctx, cancel := context.WithTimeout(context.Background(), oneCall)
		defer cancel()
		return k.Servers.Drop(ctx, s, id)
	})
}

// TakeIn returns once a file has no journal, or an error if that can't be now.
func (k *Keeper) TakeIn(ctx context.Context, ino uint64) error {
	k.mu.Lock()
	j := k.busy[ino]
	if j == nil {
		j = &job{done: make(chan struct{})}
		if k.busy == nil {
			k.busy = map[uint64]*job{}
		}
		k.busy[ino] = j
		go func() { // whoever asked may give up, and others wait for it too
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), perJob)
			defer cancel()
			j.err = k.take(ctx, ino)
			k.mu.Lock()
			delete(k.busy, ino)
			if j.err == nil {
				delete(k.stuck, ino)
			} else if s, ok := k.stuck[ino]; ok || ctx.Err() == nil {
				if !ok {
					if s.since = time.Now(); k.stuck == nil {
						k.stuck = map[uint64]stuck{}
					}
				}
				s.err = j.err
				k.stuck[ino] = s
			}
			k.mu.Unlock()
			close(j.done)
		}()
	}
	k.mu.Unlock()
	select {
	case <-j.done:
		return j.err
	case <-ctx.Done():
		return &meta.Error{Code: meta.Unavailable, Text: "waiting for a file's journal: " + ctx.Err().Error()}
	}
}

// Stuck lists files whose journals couldn't be taken in for some seconds.
func (k *Keeper) Stuck() (l []meta.Stuck) {
	k.mu.Lock()
	for ino, s := range k.stuck {
		if time.Since(s.since) > 3*lookEach {
			l = append(l, meta.Stuck{Ino: ino, Since: s.since.UnixNano(), Why: s.err.Error()})
		}
	}
	k.mu.Unlock()
	slices.SortFunc(l, func(a, b meta.Stuck) int { return cmp.Compare(a.Ino, b.Ino) })
	k.State.View(func(v *meta.View) error {
		l = slices.DeleteFunc(l, func(s meta.Stuck) bool { _, ok := v.Journal(s.Ino); return !ok })
		for n := range l {
			j, _ := v.Journal(l[n].Ino)
			l[n].Servers, l[n].Path = j.Servers, v.PathOf(l[n].Ino)
		}
		return nil
	})
	return l
}

// GiveUp has a file be as it was last saved. What is only in its journal is lost.
func (k *Keeper) GiveUp(ctx context.Context, ino uint64) error {
	var j *meta.Journal
	if err := k.State.View(func(v *meta.View) error { j, _ = v.Journal(ino); return nil }); err != nil {
		return err
	}
	if j == nil {
		return &meta.Error{Code: meta.NoEntry, Text: "the file has no journal"}
	}
	k.mu.Lock()
	_, ok := k.stuck[ino]
	k.mu.Unlock()
	if !ok {
		return &meta.Error{Code: meta.Invalid, Text: "the file's journal can be read, or nobody has tried yet"}
	}
	if err := k.Do(ctx, "journal-seal", &meta.SealJournal{Ino: ino, ID: j.ID}, nil); err != nil {
		return err
	}
	k.Log.Warn("a journal was given up by hand, and the last changes of a file with it", "file", ino, "servers", j.Servers)
	return k.Do(ctx, "journal-taken", &meta.JournalTaken{Ino: ino, ID: j.ID}, nil)
}

func (k *Keeper) take(ctx context.Context, ino uint64) error {
	var j *meta.Journal
	if err := k.State.View(func(v *meta.View) error { j, _ = v.Journal(ino); return nil }); err != nil || j == nil {
		return err
	}
	// First of all in the log. Then Upto doesn't change any more but by this.
	sealed := &meta.Journal{}
	if err := k.Do(ctx, "journal-seal", &meta.SealJournal{Ino: ino, ID: j.ID}, sealed); meta.CodeOf(err) == meta.JournalGone {
		return nil
	} else if err != nil {
		return &meta.Error{Code: meta.Unavailable, Text: err.Error()}
	}
	j = sealed
	from, st, err := k.seal(ctx, j)
	if err != nil {
		return err
	}
	if len(from) > 0 && st.Last > j.Upto {
		if st.First > j.Upto+1 {
			k.Log.Error("a journal begins later than its file ends: the masters were set back, and what is between is lost", "file", ino, "from", j.Upto+1, "to", st.First-1)
		}
		if err := k.put(ctx, j, from, st.Last); err != nil {
			return err
		}
	}
	if err := k.Do(ctx, "journal-taken", &meta.JournalTaken{Ino: ino, ID: j.ID}, nil); err != nil {
		return &meta.Error{Code: meta.Unavailable, Text: err.Error()}
	}
	go k.drop(j.Servers, j.ID)
	return nil
}

// seal has all chunk servers of a journal take no more, and returns those that
// have the most of it.
//
// Every change that was acknowledged is on all of them. So one is enough that has
// surely lost nothing. If there is none, all have to be looked at.
func (k *Keeper) seal(ctx context.Context, j *meta.Journal) (from []string, best State, err error) {
	type found struct {
		server string
		st     State
		err    error
	}
	l := make([]found, len(j.Servers))
	k.all(j.Servers, func(s string) error {
		ctx, cancel := context.WithTimeout(ctx, oneCall)
		defer cancel()
		st, err := k.Servers.Seal(ctx, s, j.ID)
		l[slices.Index(j.Servers, s)] = found{s, st, err}
		return nil
	})
	whole, missing := false, ""
	for _, f := range l {
		switch {
		case errors.Is(f.err, ErrUnknown):
		case f.err != nil:
			if !k.Gone(f.server) {
				missing = f.server + ": " + f.err.Error()
			}
		default:
			whole = whole || f.st.Whole
			if len(from) == 0 || f.st.Last > best.Last {
				from, best = nil, f.st
			}
			if f.st.Last == best.Last {
				from = append(from, f.server)
			}
		}
	}
	if whole {
		return from, best, nil
	}
	if len(from) == 0 {
		// Those that are gone could still come back.
		for _, f := range l {
			if f.err != nil && !errors.Is(f.err, ErrUnknown) {
				missing = f.server + ": " + f.err.Error()
			}
		}
	}
	if missing != "" {
		return nil, best, &meta.Error{Code: meta.Unavailable, Text: fmt.Sprintf("the last changes of file %d are on a chunk server that doesn't answer: %s", j.Ino, missing)}
	}
	if len(from) == 0 {
		k.Log.Error("a journal is on none of its chunk servers any more: the last changes of a file are lost", "file", j.Ino, "servers", j.Servers)
	} else {
		k.Log.Warn("no chunk server surely has all of a journal: the last moments of a file may be missing", "file", j.Ino, "servers", j.Servers)
	}
	return from, best, nil
}

// put has all changes up to last put in the file.
func (k *Keeper) put(ctx context.Context, j *meta.Journal, from []string, last uint64) error {
	c := k.Client()
	for at := j.Upto; at < last; {
		after := at
		var spans []client.Span
		var mtime int64
		for size := 0; at < last && size < atOnce; {
			var l []Change
			err := errors.New("nowhere")
			for _, s := range from {
				one, cancel := context.WithTimeout(ctx, 4*oneCall)
				l, err = k.Servers.Read(one, s, j.ID, at)
				cancel()
				if err == nil && len(l) == 0 {
					err = errors.New("it ends too early")
				}
				if err == nil {
					break
				}
			}
			if err != nil {
				return &meta.Error{Code: meta.Unavailable, Text: fmt.Sprintf("reading the journal of file %d: %v", j.Ino, err)}
			}
			for _, x := range l {
				m, s, err := Unpack(x.Body)
				if err != nil {
					return &meta.Error{Code: meta.Unavailable, Text: err.Error()}
				}
				mtime, spans = m, append(spans, s...)
				size += len(x.Body)
				at = x.N
			}
		}
		_, err := c.WriteAttrs(client.ByJournal(ctx, &meta.ByJournal{ID: j.ID, Upto: at, Taker: true, After: after}), j.Ino, spans, mtime, nil)
		if err != nil {
			return &meta.Error{Code: meta.Unavailable, Text: fmt.Sprintf("taking in the journal of file %d: %v", j.Ino, err)}
		}
	}
	return nil
}

// Run takes in those that nobody writes any more, until ctx ends.
func (k *Keeper) Run(ctx context.Context) {
	told := map[uint64]time.Time{}
	for {
		select {
		case <-time.After(lookEach):
		case <-ctx.Done():
			return
		}
		var l []uint64
		k.State.View(func(v *meta.View) error {
			for _, j := range v.Journals() {
				if j.Sealed || slices.ContainsFunc(j.Servers, k.Leave) {
					l = append(l, j.Ino)
				}
			}
			return nil
		})
		var wg sync.WaitGroup
		var mu sync.Mutex
		slots := make(chan struct{}, 4)
		for _, ino := range l {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				err := k.TakeIn(ctx, ino)
				mu.Lock()
				defer mu.Unlock()
				if err != nil && ctx.Err() == nil && time.Since(told[ino]) > time.Minute {
					told[ino] = time.Now()
					k.Log.Warn("a file can't be used until its journal is taken in", "file", ino, "error", err)
				}
			})
		}
		wg.Wait()
		if len(l) == 0 {
			clear(told)
		}
	}
}
