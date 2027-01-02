package client

import (
	"context"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Tools that copy trees set a new folder's owner, mode and time one by one, and
// the time once more at the end. While this client holds the folder they wait
// here a moment and are saved as one change, with the hold's rules: others see
// them, as asking for the folder calls it back.

type dirAttrs struct {
	a       meta.Attrs
	since   time.Time
	sending chan struct{} // while it is saved; closed after that. Nothing changes then.
}

const (
	attrsWait = 200 * time.Millisecond
	attrsMost = 20_000
)

// over returns a folder as it will be. m.mu is held.
func (m *memory) over(i *meta.Inode) *meta.Inode {
	if i == nil || i.Kind != meta.Dir {
		return i
	}
	p, t := m.holds.attrs[i.Ino], m.holds.touched[i.Ino]
	// A time that was set doesn't count any more, even one in the future.
	made := m.holds.waits(i.Ino) && (t > i.Mtime || i.Mtime > i.Ctime)
	if p == nil && !made {
		return i
	}
	x := *i
	if made {
		x.Mtime, x.Ctime = t, max(t, i.Ctime)
	}
	if p != nil {
		set(&x.Mode, p.a.Mode)
		set(&x.UID, p.a.UID)
		set(&x.GID, p.a.GID)
		set(&x.Mtime, p.a.Mtime)
		set(&x.Atime, p.a.Atime)
		x.Ctime = max(x.Ctime, p.since.UnixNano())
	}
	return &x
}

// asHere is over for an answer of the master's.
func (c *Client) asHere(i *meta.Inode) *meta.Inode {
	if c.mem.noDrafts() || i.Kind != meta.Dir {
		return i
	}
	c.mem.mu.Lock()
	defer c.mem.mu.Unlock()
	return c.mem.over(i)
}

// SetSoon sets the attributes of a folder this client holds, here first. It
// returns nil if they have to be set the usual way: also when that takes a
// permission away, which nobody should find undone after a crash.
func (c *Client) SetSoon(ino uint64, a *meta.Attrs) *meta.Inode {
	m := c.mem
	if m.noDrafts() || a.Type != nil || a.Meta != nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := &m.holds
	d, x, p := m.draftDir(ino), h.dirs[ino], h.attrs[ino]
	if d != nil && !h.tried[ino] && p == nil && m.good() { // nobody else sees it
		n := *d
		set(&n.Mode, a.Mode)
		set(&n.UID, a.UID)
		set(&n.GID, a.GID)
		n.Mode &= 07777
		n.Ctime = time.Now().UnixNano()
		if a.Mtime == nil || len(h.names[ino]) == 0 {
			set(&n.Mtime, a.Mtime)
			set(&n.Atime, a.Atime)
			h.drafts[ino] = &n
			return m.over(&n)
		}
	}
	i := m.dir(ino)
	if d == nil && (x == nil || x.giving) || !m.good() || i == nil || p != nil && p.sending != nil || p == nil && len(h.attrs) >= attrsMost {
		return nil
	}
	if mode := m.over(i).Mode; mode&06000 != 0 || a.Mode != nil && (*a.Mode&06000 != 0 || mode&^*a.Mode != 0) {
		return nil
	}
	if p == nil {
		p = &dirAttrs{since: time.Now()}
		h.attrs[ino] = p
		if !h.saving {
			h.saving = true
			go m.saveAttrs()
		}
	}
	for _, v := range []struct{ to, from **uint32 }{{&p.a.Mode, &a.Mode}, {&p.a.UID, &a.UID}, {&p.a.GID, &a.GID}} {
		if *v.from != nil {
			*v.to = *v.from
		}
	}
	if a.Mtime != nil {
		p.a.Mtime = a.Mtime
	}
	if a.Atime != nil {
		p.a.Atime = a.Atime
	}
	return m.over(i)
}

// touchedNow is called when a folder's content changes here, after which a time
// that was set before isn't its time any more. It says no while that is being
// saved. m.mu is held.
func (m *memory) touchedNow(dir uint64) bool {
	if p := m.holds.attrs[dir]; p != nil {
		if p.sending != nil {
			return false
		}
		p.a.Mtime = nil
	}
	return true
}

// touching is touchedNow for changes made the usual way, and waits.
func (m *memory) touching(ctx context.Context, dirs ...uint64) error {
	if m.noDrafts() {
		return nil
	}
	for _, dir := range dirs {
		for {
			m.mu.Lock()
			var wait chan struct{}
			if !m.touchedNow(dir) {
				wait = m.holds.attrs[dir].sending
			}
			m.mu.Unlock()
			if wait == nil {
				break
			}
			select {
			case <-wait:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

// settleAttrs saves a folder's attributes, if any wait.
func (m *memory) settleAttrs(ctx context.Context, dir uint64) error {
	m.mu.Lock()
	p := m.holds.attrs[dir]
	for p != nil && p.sending != nil {
		wait := p.sending
		m.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
		m.mu.Lock()
		p = m.holds.attrs[dir]
	}
	if p == nil {
		m.mu.Unlock()
		return nil
	}
	p.sending = make(chan struct{})
	a, since := p.a, p.since.UnixNano()
	m.mu.Unlock()

	err := m.placed(ctx, dir)
	if err == nil && a.Mtime != nil { // what was made before changes the time as well
		err = m.settleDrafts(ctx, dir)
	}
	if err == nil && (a.Mode != nil || a.UID != nil || a.GID != nil || a.Mtime != nil || a.Atime != nil) {
		_, err = do[meta.Inode](m.c, ctx, "setattr", &meta.SetAttr{Ino: dir, Attrs: a, Shown: since})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	close(p.sending)
	p.sending = nil
	switch meta.CodeOf(err) {
	case meta.OK, meta.Stale, meta.NoBucket, meta.Invalid, meta.NoEntry:
		delete(m.holds.attrs, dir) // done, or it never will be
	default:
		p.since = time.Now()
	}
	return err
}

// saveAttrs saves all that wait, each after a moment, until there are none.
func (m *memory) saveAttrs() {
	slots := make(chan struct{}, 32)
	for {
		m.mu.Lock()
		var due []uint64
		for dir, p := range m.holds.attrs {
			if p.sending == nil && time.Since(p.since) >= attrsWait {
				due = append(due, dir)
			}
		}
		if len(m.holds.attrs) == 0 || m.c.ctx.Err() != nil {
			m.holds.saving = false
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		for _, dir := range due {
			slots <- struct{}{}
			go func() {
				defer func() { <-slots }()
				ctx, cancel := m.c.patience(m.c.ctx)
				defer cancel()
				m.settleAttrs(ctx, dir) // what fails is tried again
			}()
		}
		time.Sleep(attrsWait / 4)
	}
}

// SettleAll saves all folders that are drafts, all that was removed, and the
// attributes of all.
func (c *Client) SettleAll(ctx context.Context) error {
	m := c.mem
	if m.noDrafts() {
		return nil
	}
	m.mu.Lock()
	var l, made []uint64
	x := m.holds.gone.end()
	for dir := range m.holds.attrs {
		l = append(l, dir)
	}
	for ino, i := range m.holds.drafts {
		if i.Kind == meta.Dir {
			made = append(made, ino)
		}
	}
	m.mu.Unlock()
	if err := m.sent(ctx, x); err != nil {
		return err
	}
	if err := each(made, func(dir uint64) error { return m.placed(ctx, dir) }); err != nil {
		return err
	}
	return each(l, func(dir uint64) error { return m.settleAttrs(ctx, dir) })
}

// each calls fn for all, some at once.
func each(l []uint64, fn func(uint64) error) error {
	var first error
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 64)
	for _, n := range l {
		slots <- struct{}{}
		wg.Go(func() {
			if err := fn(n); err != nil {
				mu.Lock()
				first = err
				mu.Unlock()
			}
			<-slots
		})
	}
	wg.Wait()
	return first
}
