package watch

import (
	"context"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Filler puts in folders that were cloned what they are to have: see
// internal/meta/like.go.
type Filler struct {
	State *meta.State
	// Do adds an operation of the master's own to the log.
	Do func(ctx context.Context, op string, body any) error

	mu   sync.Mutex
	busy map[uint64]chan struct{} // folders being filled, closed when done
}

// Fill returns once what is in a folder can be seen and changed.
func (f *Filler) Fill(ctx context.Context, dir uint64) error {
	for {
		var next uint64
		if err := f.State.View(func(v *meta.View) error { next = v.Next(dir); return nil }); err != nil || next == 0 {
			return err
		}
		if err := f.step(ctx, next); err != nil {
			return err
		}
	}
}

// step goes on with a folder, or waits for who does.
func (f *Filler) step(ctx context.Context, ino uint64) error {
	var l []uint64
	if err := f.State.View(func(v *meta.View) error { l = v.Unfilled(ino, ino); return nil }); err != nil {
		return err
	}
	f.mu.Lock()
	if c := f.busy[ino]; c != nil {
		f.mu.Unlock()
		select {
		case <-c:
			return nil
		case <-ctx.Done():
			return &meta.Error{Code: meta.Unavailable, Text: ctx.Err().Error()}
		}
	}
	if f.busy == nil {
		f.busy = map[uint64]chan struct{}{}
	}
	c := make(chan struct{})
	f.busy[ino] = c
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.busy, ino)
		f.mu.Unlock()
		close(c)
	}()
	return f.Do(ctx, "fill", &meta.Fill{Inos: l})
}

// Run fills all others, until ctx is done.
func (f *Filler) Run(ctx context.Context, failed func(error)) {
	for from := uint64(0); ctx.Err() == nil; {
		var l []uint64
		err := f.State.View(func(v *meta.View) error { l = v.Unfilled(0, from); return nil })
		if err == nil && len(l) > 0 {
			if err = f.Do(ctx, "fill", &meta.Fill{Inos: l}); err == nil {
				from = l[len(l)-1] // those before it were removed one by one, which is slow to look through
				continue
			}
		}
		wait := 100 * time.Millisecond
		if err != nil && ctx.Err() == nil {
			failed(err)
			wait = time.Second
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	}
}
