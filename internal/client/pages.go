package client

import (
	"context"
	"sync"

	"github.com/paularlott/sennitfs/internal/meta"
)

// pages fetches the next page of a large folder while a program is still busy with
// the one before.
type pages struct {
	mu   sync.Mutex
	next map[uint64]*page // by folder
}

type page struct {
	after string
	max   int
	done  chan struct{}
	p     *meta.DirPage // nil if it failed
}

const pagesMost = 16 // folders

// take returns the page that was fetched ahead, nil if there is none. A listing that
// begins must not get what was fetched before it did, so that ends it.
func (c *Client) takePage(ctx context.Context, ino uint64, after string, max int) *meta.DirPage {
	c.pages.mu.Lock()
	x := c.pages.next[ino]
	delete(c.pages.next, ino)
	c.pages.mu.Unlock()
	if x == nil || after == "" || x.after != after || x.max != max {
		return nil
	}
	select {
	case <-x.done:
	case <-ctx.Done():
		return nil
	}
	if x.p == nil || !c.mem.current(ino, x.p.List) {
		return nil
	}
	return x.p
}

// fetchPage fetches what follows a page.
func (c *Client) fetchPage(ino uint64, p *meta.DirPage, max int) {
	if c.mem == nil || !p.More || len(p.List) == 0 {
		return
	}
	x := &page{after: p.List[len(p.List)-1].EntryKey(), max: max, done: make(chan struct{})}
	c.pages.mu.Lock()
	defer c.pages.mu.Unlock()
	if c.pages.next == nil {
		c.pages.next = map[uint64]*page{}
	}
	if len(c.pages.next) >= pagesMost { // programs that didn't go on
		clear(c.pages.next)
	}
	c.pages.next[ino] = x
	go func() {
		defer close(x.done)
		ctx, cancel := c.patience(c.ctx)
		defer cancel()
		if p, err := c.readDir(ctx, ino, x.after, max); err == nil {
			x.p = p
		}
	}()
}

// current puts files of a folder as they are now into list, and says whether all
// are known, under the names they have there.
func (m *memory) current(dir uint64, list []*meta.Inode) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.listing(dir)
	if f == nil || !m.good() || m.holds.waits(dir) {
		return false
	}
	for n, i := range list {
		if e := f.names[i.Name]; e.ino != i.Ino {
			return false
		}
		k := m.known(i.Ino)
		if k == nil {
			return false
		}
		list[n] = m.over(k.i.As(dir, i.Name))
	}
	return true
}
