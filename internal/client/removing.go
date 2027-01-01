package client

import (
	"context"
	"slices"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// In a folder this client holds nobody else has any name in memory, so a name can
// be removed here first. The cluster is told a moment later, of many at once.
// Whoever asks for the folder calls it back, and that waits until all removed in
// it is gone in the cluster too.
//
// They are sent one batch after another, in the order they were removed in. So
// what is in a folder is gone before the folder is.
//
// If this machine is cut off for longer than its lease, others go on without it.
// What they changed since stays: a file is removed only in the version that was
// seen here, and a folder only if it is empty.

type removal struct {
	r     meta.Remove
	tag   uint64 // the hold it was removed under
	batch *goingBatch
}

type goingBatch struct {
	items []*removal
	taken bool        // it is being sent: nothing is added
	left  []*removal  // to be sent then
	why   []meta.Code // those were refused at last
	again int
	done  chan struct{} // closed when the cluster has answered
}

type going struct {
	names map[uint64]map[string]*removal // by folder
	inos  map[uint64]*removal
	queue []*goingBatch
	on    bool // somebody sends them
	// Folders removed here one after another, and when the last was: a program
	// removes a tree.
	run   int
	runAt time.Duration
}

// another folder was removed. The memory's mutex is held.
func (g *going) another() {
	now := watch.Now()
	if now-g.runAt > goneRun {
		g.run = 0
	}
	g.run, g.runAt = g.run+1, now
}

const (
	goneMost  = 40 // batches: then who removes more waits
	goneAfter = 4  // folders, and the next ones are held before they are come to
	goneRun   = 2 * time.Second
)

// last returns the removal in a folder that is sent last, nil for none.
func (g *going) last(dir uint64) *removal {
	if len(g.names[dir]) == 0 {
		return nil
	}
	for n := len(g.queue) - 1; n >= 0; n-- {
		l := g.queue[n].items
		for k := len(l) - 1; k >= 0; k-- {
			if l[k].r.Parent == dir {
				return l[k]
			}
		}
	}
	return nil
}

func (g *going) end() *removal {
	if len(g.queue) == 0 {
		return nil
	}
	return g.queue[len(g.queue)-1].items[0]
}

// sent waits until the cluster was told of a removal, and so of all before it.
func (m *memory) sent(ctx context.Context, x *removal) error {
	if x == nil {
		return nil
	}
	select {
	case <-x.batch.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-m.c.ctx.Done():
		return m.c.ctx.Err()
	}
}

// SettleGone waits if a name was removed here only, so that it can be used again.
func (c *Client) SettleGone(ctx context.Context, dir uint64, name string) error {
	m := c.mem
	if m.noDrafts() {
		return nil
	}
	m.mu.Lock()
	x := m.holds.gone.names[dir][name]
	m.mu.Unlock()
	return m.sent(ctx, x)
}

// RemoveSoon removes a name here, and from the cluster a moment later. It says no
// when that has to be done the usual way, which also finds what is wrong.
func (c *Client) RemoveSoon(ctx context.Context, dir uint64, name string, folder bool) bool {
	if c.mem.noDrafts() {
		return false
	}
	return c.mem.removeSoon(ctx, dir, name, folder) || c.HoldNow(ctx, dir) && c.mem.removeSoon(ctx, dir, name, folder)
}

func (m *memory) removeSoon(ctx context.Context, dir uint64, name string, folder bool) bool {
	h := &m.holds
	g := &h.gone
	m.mu.Lock()
	for len(g.queue) >= goneMost {
		x := g.queue[0].items[0]
		m.mu.Unlock()
		if m.sent(ctx, x) != nil {
			return false
		}
		m.mu.Lock()
	}
	defer m.mu.Unlock()
	i := m.mayRemove(dir, name, folder)
	if i == nil || !m.touchedNow(dir) {
		return false
	}
	x := &removal{r: meta.Remove{Parent: dir, Name: name, Dir: folder, Ino: i.Ino}, tag: h.dirs[dir].tag}
	if !folder { // which only has to be empty
		x.r.Version = i.Version
	}
	if n := len(g.queue); n == 0 || g.queue[n-1].taken || len(g.queue[n-1].items) >= meta.MaxRemoves {
		g.queue = append(g.queue, &goingBatch{done: make(chan struct{})})
	}
	x.batch = g.queue[len(g.queue)-1]
	x.batch.items = append(x.batch.items, x)
	if g.names[dir] == nil {
		g.names[dir] = map[string]*removal{}
	}
	g.names[dir][name], g.inos[i.Ino] = x, x
	m.touch(dir)
	if folder {
		g.another()
	}
	if !g.on {
		g.on = true
		go m.sendGone()
	}
	return true
}

// mayRemove returns what a name is, if this client can remove it by itself: a
// file with that one name, or a folder it holds with nothing left in it. m.mu is
// held.
func (m *memory) mayRemove(dir uint64, name string, folder bool) *meta.Inode {
	h := &m.holds
	x := h.dirs[dir]
	if x == nil || x.giving || !m.good() || h.names[dir][name] != 0 || h.gone.names[dir][name] != nil {
		return nil
	}
	x.used = watch.Now()
	d, f := m.known(dir), m.listing(dir)
	if d == nil || f == nil || m.c.ReadOnly(d.i.Bucket) || d.i.Snap != 0 {
		return nil
	}
	e := f.names[name]
	if e.ino == 0 {
		return nil
	}
	k := m.known(e.ino)
	if k == nil || (k.i.Kind == meta.Dir) != folder || k.i.Links != 0 || k.i.Lock != nil {
		return nil
	}
	if !folder {
		return k.i
	}
	in, c := h.dirs[e.ino], m.listing(e.ino)
	if in == nil || in.giving || c == nil || !c.whole || len(h.names[e.ino]) > 0 || h.attrs[e.ino] != nil || h.placing[e.ino] != nil || len(h.late[e.ino]) > 0 {
		return nil
	}
	for n, x := range c.names {
		if x.ino != 0 && h.gone.names[e.ino][n] == nil {
			return nil
		}
	}
	return k.i
}

// sendGone tells the cluster of what was removed until there is no more.
func (m *memory) sendGone() {
	g := &m.holds.gone
	for try := 0; ; {
		m.mu.Lock()
		if len(g.queue) == 0 || m.c.ctx.Err() != nil {
			g.on = false
			m.mu.Unlock()
			return
		}
		b := g.queue[0]
		if !b.taken {
			b.taken, b.left = true, b.items
		}
		r := &meta.RemoveMany{Items: make([]meta.Remove, len(b.left))}
		for n, x := range b.left {
			r.Items[n] = x.r
			r.Items[n].Touched = m.holds.touched[x.r.Parent]
		}
		m.mu.Unlock()

		var codes []meta.Code
		ctx, cancel := m.c.patience(m.c.ctx)
		_, _, err := m.c.do(ctx, "remove-many", r, &codes, nil)
		cancel()
		switch meta.CodeOf(err) {
		case meta.OK:
		case meta.Denied, meta.ReadOnly, meta.Retained, meta.NoBucket, meta.Invalid, meta.TooBig, meta.Stale:
			m.c.log.Error("what was removed here is still in the cluster, which refuses to remove it", "names", len(r.Items), "error", err)
		default:
			// It may have been done. Asked again, those are found to be gone.
			if try++; try == 3 {
				m.c.log.Warn("the cluster can't be told yet of what was removed", "names", len(r.Items), "error", err)
			}
			wait(m.c.ctx, try)
			continue
		}
		if m.ownChanges(b, codes) {
			continue
		}
		try = 0
		m.wentGone(b)
	}
}

// ownChanges says whether to ask again for some that were refused: files that
// changed since, in folders that were held all the time. So it was this client,
// by a write that was on its way.
func (m *memory) ownChanges(b *goingBatch, codes []meta.Code) bool {
	var left []*removal
	var why []meta.Code
	own := false
	for n, x := range b.left {
		if n >= len(codes) || codes[n] == meta.OK || codes[n] == meta.NoEntry || codes[n] == meta.Stale {
			continue
		}
		left, why = append(left, x), append(why, codes[n])
		if codes[n] != meta.Changed || b.again >= 5 {
			continue
		}
		i := &meta.Inode{}
		ctx, cancel := m.c.patience(m.c.ctx)
		_, _, err := m.c.query(ctx, "inode", &meta.QInode{Ino: x.r.Ino}, i)
		cancel()
		m.mu.Lock()
		d := m.holds.dirs[x.r.Parent]
		if err == nil && d != nil && d.tag == x.tag && m.good() {
			x.r.Version, own = i.Version, true
		}
		m.mu.Unlock()
	}
	b.left, b.why = left, why
	b.again++
	return own
}

// wentGone notes that the cluster has answered.
func (m *memory) wentGone(b *goingBatch) {
	h := &m.holds
	g := &h.gone
	m.mu.Lock()
	defer m.mu.Unlock()
	var tags []uint64
	for _, x := range b.items {
		delete(g.names[x.r.Parent], x.r.Name)
		if len(g.names[x.r.Parent]) == 0 {
			delete(g.names, x.r.Parent)
			if !h.waits(x.r.Parent) {
				delete(h.touched, x.r.Parent)
			}
		}
		delete(g.inos, x.r.Ino)
		if n := slices.Index(b.left, x); n >= 0 {
			// Only after the hold was lost without being called back.
			m.c.log.Warn("another machine changed what was removed here, while this one was cut off: it stays",
				"folder", x.r.Parent, "name", x.r.Name, "why", b.why[n])
			continue
		}
		if x.r.Dir { // there are no more drafts to be made in it
			if y := h.dirs[x.r.Ino]; y != nil && !y.giving {
				delete(h.dirs, x.r.Ino)
				delete(h.tags, y.tag)
				tags = append(tags, y.tag)
			}
		}
	}
	g.queue = g.queue[1:]
	close(b.done)
	if len(tags) > 0 {
		go m.release(m.id, tags...)
	}
}

// removing says whether a program is removing a tree. m.mu is taken.
func (m *memory) removing() bool {
	if m.noDrafts() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removingNow()
}

func (m *memory) removingNow() bool {
	return m.holds.gone.run >= goneAfter && watch.Now()-m.holds.gone.runAt < goneRun
}

// holdAhead holds a folder that a program removing a tree will come to next, and
// learns what is in it.
func (m *memory) holdAhead(ctx context.Context, dir uint64) bool {
	if m.noDrafts() {
		return false
	}
	m.mu.Lock()
	h, now := &m.holds, watch.Now()
	w := h.wants[dir]
	if !m.good() || !m.removingNow() || h.dirs[dir] != nil || m.draftDir(dir) != nil || h.gone.inos[dir] != nil ||
		len(h.dirs) >= holdMost || w != nil && now < w.not {
		m.mu.Unlock()
		return false
	}
	h.wants[dir] = &wanted{n: holdAfter, since: now, not: now + holdAgain}
	tag := m.newTag()
	m.mu.Unlock()
	return m.hold(ctx, dir, tag)
}
