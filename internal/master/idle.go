package master

import (
	"slices"
	"time"

	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/wire"
)

// A bucket can have other places for chunks that nobody has read for long. The
// chunk servers note when each was read. The round over all chunks finds those
// that are idle now; reads of them are told at once, and bring them back.

// watching says what a chunk server is to note of reads.
func (t *term) watching(s *meta.Server) (keep time.Duration, watch []string) {
	t.view(func(v *meta.View) error {
		for _, b := range v.Buckets() {
			if b.Idle == nil {
				continue
			}
			keep = max(keep, time.Duration(b.Idle.After))
			takes := func(l []meta.Group, disk string) bool {
				return slices.ContainsFunc(l, func(g meta.Group) bool { return g.Takes(s.TagsOf(disk)) })
			}
			var only, all []string
			for _, d := range s.Disks {
				if takes(b.Idle.Groups, d.ID) {
					all = append(all, d.ID)
					if !takes(b.Rule(false), d.ID) {
						only = append(only, d.ID)
					}
				}
			}
			// Where disks are only for idle chunks, reads of others needn't be told.
			if len(only) > 0 {
				all = only
			}
			watch = append(watch, all...)
		}
		return nil
	})
	slices.Sort(watch)
	return keep, slices.Compact(watch)
}

// lastUse is what is known of when a chunk was used.
type lastUse struct {
	read, since int64 // Unix seconds: the last read, and from when on it is known
	stored      int64 // the oldest copy
}

func (u *lastUse) add(i found) {
	u.read, u.since = max(u.read, i.read), max(u.since, i.since)
	if s := i.StoredAt / 1000; u.stored == 0 || s < u.stored {
		u.stored = s
	}
}

func (u *lastUse) idle(after time.Duration) bool {
	return u.since > 0 && time.Since(time.Unix(max(u.read, u.since, u.stored), 0)) > after
}

// idled notes that chunks are idle, and has them moved.
func (t *term) idled(l []meta.Hash) error {
	if len(l) == 0 {
		return nil
	}
	if err := t.own(t.ctx, "chunks-idle", &meta.IdleChunks{Hashes: l, Idle: true}, nil); err != nil {
		return err
	}
	t.place(l...)
	return nil
}

// wakes counts reads of chunks that may be idle.
type wakes struct {
	in   chan []meta.Hash
	seen map[meta.Hash][]time.Time
}

const wakeMost = 100_000 // chunks whose reads are counted

func (t *term) told(l []meta.Hash) {
	if len(l) > 0 {
		select {
		case t.wakes.in <- l:
		default: // there will be more
		}
	}
}

// waking takes chunks that are read again out of the idle ones.
func (t *term) waking() {
	for {
		var l []meta.Hash
		select {
		case l = <-t.wakes.in:
		case <-t.ctx.Done():
			return
		}
		if up := t.awake(l, time.Now()); len(up) > 0 {
			if err := t.own(t.ctx, "chunks-idle", &meta.IdleChunks{Hashes: up}, nil); err != nil {
				t.log.Warn("noting that chunks are in use again", "error", err)
				continue
			}
			t.place(up...)
		}
	}
}

func (t *term) awake(l []meta.Hash, now time.Time) (up []meta.Hash) {
	t.view(func(v *meta.View) error {
		for _, h := range l {
			c, ok := v.Chunk(h)
			if !ok || !c.Idle {
				continue
			}
			x := v.Idles(c)
			if x == nil {
				continue
			}
			at := slices.DeleteFunc(append(t.wakes.seen[h], now), func(a time.Time) bool { return now.Sub(a) > time.Duration(x.Within) })
			if len(at) >= x.Reads {
				delete(t.wakes.seen, h)
				up = append(up, h)
				continue
			}
			if len(t.wakes.seen) >= wakeMost {
				clear(t.wakes.seen)
			}
			t.wakes.seen[h] = at
		}
		return nil
	})
	return up
}

func newWakes() wakes {
	return wakes{in: make(chan []meta.Hash, 100), seen: map[meta.Hash][]time.Time{}}
}

func (t *term) welcome(h *wire.Hello, draining []string) *wire.Welcome {
	w := &wire.Welcome{Epoch: t.epoch, Draining: draining}
	s := h.Server
	t.view(func(v *meta.View) error {
		for _, x := range v.Servers() {
			if x.ID == s.ID {
				s = *x
			}
		}
		return nil
	})
	w.Keep, w.Watch = t.watching(&s)
	t.told(h.Read)
	return w
}
