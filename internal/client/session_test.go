package client

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// stuck is a master that answers all but one request at once, and keeps to what
// real ones allow.
type stuck struct {
	Cluster
	t    *testing.T
	free chan struct{}
	last atomic.Uint64
}

func (h *stuck) Command(ctx context.Context, c *meta.Command) (*meta.Reply, error) {
	switch {
	case c.Op == "session-open":
		return &meta.Reply{Body: meta.Encode(&meta.Session{ID: 1})}, nil
	case c.Session == 0:
	case c.Seq-c.Done > meta.MaxAnswers:
		h.t.Errorf("request %d is asked for although %d has no answer", c.Seq, c.Done+1)
	case c.Seq == 1:
		select {
		case <-h.free:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for l := h.last.Load(); c.Seq > l && !h.last.CompareAndSwap(l, c.Seq); l = h.last.Load() {
	}
	return &meta.Reply{Index: c.Seq}, nil
}

func (h *stuck) Elsewhere() {}

// While one request has no answer the masters keep those to all later ones. A
// client doesn't ask for more than they do keep, and goes on afterwards.
func TestOneWithoutAnswer(t *testing.T) {
	h := &stuck{t: t, free: make(chan struct{})}
	c := New(Config{Cluster: h, Gateway: "g", Kind: "test"})
	defer c.Close()
	if _, err := c.session(t.Context()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	ask := func() {
		if err := c.Do(t.Context(), "x", struct{}{}, nil); err != nil {
			t.Error(err)
		}
	}
	wg.Go(ask)
	for {
		c.mu.Lock()
		n := c.sess.next
		c.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	for range 8 {
		wg.Go(func() {
			for range meta.MaxAnswers / 6 {
				ask()
			}
		})
	}
	for until := time.Now().Add(20 * time.Second); h.last.Load() < meta.MaxAnswers && time.Now().Before(until); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if n := h.last.Load(); n != meta.MaxAnswers {
		t.Errorf("it got to request %d, not %d", n, meta.MaxAnswers)
	}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := c.Do(short, "x", struct{}{}, nil); err == nil || short.Err() == nil {
		t.Error("one that has to wait doesn't end with its context:", err)
	}
	close(h.free)
	wg.Wait()
	if n := h.last.Load(); n != 1+8*(meta.MaxAnswers/6) {
		t.Errorf("it ended with request %d", n)
	}
}
