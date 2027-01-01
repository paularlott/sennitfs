package master

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// lifecycle deletes what buckets' rules say, once a day for each: see
// internal/meta/lifecycle.go. A master that takes over begins the day's work anew,
// and finds only what is left of it.
func (t *term) lifecycle(fill *watch.Filler) {
	for sleep(t.ctx, 5*time.Second) {
		var today []*meta.LifeWalk
		t.view(func(v *meta.View) error { today = v.LifeToday(logNow(v)); return nil })
		for _, w := range today {
			n, err := t.expire(w, fill)
			switch {
			case t.ctx.Err() != nil:
				return
			case meta.CodeOf(err) == meta.Changed || meta.CodeOf(err) == meta.NoBucket:
			case err != nil:
				t.log.Warn("lifecycle rules", "bucket", w.Bucket, "deleted", n, "error", err) // and again in a moment
			case n > 0:
				t.log.Info("lifecycle rules", "bucket", w.Bucket, "deleted", n)
			}
		}
	}
}

func (t *term) expire(w *meta.LifeWalk, fill *watch.Filler) (deleted int, err error) {
	last := 0
	for more := true; more; {
		if !sleep(t.ctx, 5*time.Millisecond) { // others come first
			return deleted, t.ctx.Err()
		}
		var items []meta.LifeItem
		err := t.view(func(v *meta.View) (err error) {
			items, more, err = v.LifeNext(w, logNow(v), last)
			return err
		})
		var e *meta.Error
		if errors.As(err, &e) && e.Code == meta.Unfilled {
			if err := fill.Fill(t.ctx, e.Ino); err != nil {
				return deleted, err
			}
			more = true
			continue
		}
		if err != nil {
			return deleted, err
		}
		last = 0
		for some := range slices.Chunk(items, meta.MaxExpire) {
			var out meta.Expired
			if err := t.asClient("expire", &meta.Expire{Bucket: w.Bucket, Items: some}, &out); err != nil {
				return deleted, err
			}
			last += out.Deleted
			deleted += out.Deleted
			if !sleep(t.ctx, 5*time.Millisecond) {
				return deleted, t.ctx.Err()
			}
		}
	}
	return deleted, t.m.own(t.ctx, "lifecycle-done", w.Done(), nil)
}

// asClient makes a change as if somebody had asked for it, so that what mounts
// hold or have in journals is handed over first.
func (t *term) asClient(op string, body, out any) error {
	ctx, cancel := context.WithTimeout(t.ctx, time.Minute)
	defer cancel()
	c := meta.NewCommand(op, body)
	r, err := t.hub.Command(ctx, 0, c, t.m.state, func() (*meta.Reply, error) { return t.m.do(ctx, c) })
	if err != nil {
		return err
	}
	if r.Err != nil {
		return r.Err
	}
	if out == nil {
		return nil
	}
	return meta.Decode(r.Body, out)
}
