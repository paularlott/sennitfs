package nfs

import (
	"context"
	"sync"
)

// byteBudget bounds what the requests being handled hold in memory. When the
// cluster can't take writes for a while, every client sends as many as it can.
//
// It is taken when a request has arrived as a whole, so who only announces one
// or stops in the middle holds nothing up. Whoever has some doesn't wait for a
// request that comes later, so it is always given back.
type byteBudget struct {
	mu    sync.Mutex
	n     int64
	freed chan struct{} // closed when some is given back; nil when nobody waits
}

// budgetFree is what a request may have without being counted.
const budgetFree = 64 << 10

// take waits until there is room for n of limit, or nothing else is held. It is
// false when ctx ended.
func (b *byteBudget) take(ctx context.Context, n, limit int64) bool {
	if n <= budgetFree {
		return true
	}
	for {
		b.mu.Lock()
		if limit <= 0 || b.n == 0 || b.n+n <= limit {
			b.n += n
			b.mu.Unlock()
			return true
		}
		if b.freed == nil {
			b.freed = make(chan struct{})
		}
		freed := b.freed
		b.mu.Unlock()
		select {
		case <-freed:
		case <-ctx.Done():
			return false
		}
	}
}

func (b *byteBudget) give(n int64) {
	if n <= budgetFree {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n -= n
	if b.freed != nil {
		close(b.freed)
		b.freed = nil
	}
}

func (b *byteBudget) used() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n
}
