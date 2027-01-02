package client

import (
	"context"
	"errors"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// A folder made in one this client holds is first a draft as well: whoever makes
// many, one after another, doesn't wait for the cluster each time. Nobody else
// can know of it, so all in it is this client's to make.
//
// It is saved by itself a moment later, always before anything in it, and with a
// hold on it. So who asks for the folder it is in gets to see it, and has to wait
// there for what is in it, as with any other folder that is held.

const (
	dirWait  = 10 * time.Millisecond // for what a program sets of it next
	dirAgain = time.Second           // after a failure
	dirMost  = 20_000
)

type queued struct {
	ino uint64
	at  time.Time
}

// draftDir returns a folder that is a draft, nil for anything else. m.mu is held.
func (m *memory) draftDir(ino uint64) *meta.Inode {
	if i := m.holds.drafts[ino]; i != nil && i.Kind == meta.Dir {
		return i
	}
	return nil
}

// dir returns a folder as the cluster has it, or a draft, nil when it isn't
// known. m.mu is held.
func (m *memory) dir(ino uint64) *meta.Inode {
	if i := m.draftDir(ino); i != nil {
		return i
	}
	if k := m.known(ino); k != nil && k.i.Kind == meta.Dir {
		return k.i
	}
	return nil
}

// DraftDir makes a folder here only. It returns nil when that can't be done, and
// it is to be made the usual way.
func (c *Client) DraftDir(r *meta.Make) *meta.Inode {
	m := c.mem
	if m.noDrafts() || !meta.ValidName(r.Name) {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := &m.holds
	if h.newDirs >= dirMost || !m.mayDraft(r.Parent, r.Name) || !m.touchedNow(r.Parent) {
		return nil
	}
	ino := m.number()
	if ino == 0 {
		return nil
	}
	d := m.over(m.dir(r.Parent))
	now := time.Now().UnixNano()
	i := &meta.Inode{Ino: ino, Bucket: d.Bucket, Kind: meta.Dir, Mode: r.Mode & 07777, UID: r.UID, GID: r.GID,
		Mtime: now, Ctime: now, Parent: r.Parent, Name: r.Name, ChunkSize: d.ChunkSize}
	if d.Mode&02000 != 0 {
		i.GID, i.Mode = d.GID, i.Mode|02000
	}
	m.putDraft(i)
	h.newDirs++
	m.queueDir(ino, dirWait)
	return i
}

// queueDir has a folder saved after a while. m.mu is held.
func (m *memory) queueDir(ino uint64, after time.Duration) {
	h := &m.holds
	h.queue = append(h.queue, queued{ino, time.Now().Add(after)})
	if !h.savingDirs {
		h.savingDirs = true
		go m.saveDirs()
	}
}

// saveDirs saves folders until there are none, many at once.
func (m *memory) saveDirs() {
	slots := make(chan struct{}, 64)
	for {
		m.mu.Lock()
		h := &m.holds
		if len(h.queue) == 0 || m.c.ctx.Err() != nil {
			h.savingDirs, h.queue = false, nil
			m.mu.Unlock()
			return
		}
		x := h.queue[0]
		h.queue = h.queue[1:]
		d := m.draftDir(x.ino)
		m.mu.Unlock()
		if d == nil {
			continue // somebody needed it earlier
		}
		time.Sleep(time.Until(x.at))
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			if m.placed(m.c.ctx, x.ino) != nil {
				m.mu.Lock()
				m.queueDir(x.ino, dirAgain)
				m.mu.Unlock()
			}
		}()
	}
}

// placed returns once the cluster has a folder, if it is a draft. One that it
// will never have is none any more either: what is in it finds that out.
func (m *memory) placed(ctx context.Context, ino uint64) error {
	if m.noDrafts() {
		return nil
	}
	for {
		m.mu.Lock()
		d := m.draftDir(ino)
		if d == nil {
			m.mu.Unlock()
			return nil
		}
		if wait := m.holds.placing[ino]; wait != nil {
			m.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		done := make(chan struct{})
		m.holds.placing[ino] = done
		m.mu.Unlock()

		err := m.placed(ctx, d.Parent)
		if err == nil {
			err = m.saveDir(ino)
		}
		m.mu.Lock()
		delete(m.holds.placing, ino)
		close(done)
		if m.draftDir(ino) == nil {
			err = nil
		}
		m.mu.Unlock()
		return err
	}
}

// saveDir makes a draft a folder in the cluster. If it fails, whether or not it
// is known to have, it is a draft still.
func (m *memory) saveDir(ino uint64) error {
	c := m.c
	// Others wait for this one too, so it doesn't end with who asked for it.
	ctx, cancel := c.patience(c.ctx)
	defer cancel()
	var x extra
	m.mu.Lock()
	d := m.draftDir(ino)
	touched := m.holds.touched[d.Parent]
	m.holds.tried[ino] = true // from here on what is set of it waits
	if m.good() && len(m.holds.dirs) < holdMost {
		x.hold = m.newTag()
	}
	m.mu.Unlock()
	r := &meta.Make{Ino: ino, Parent: d.Parent, Name: d.Name, Kind: meta.Dir, Mode: d.Mode, UID: d.UID, GID: d.GID, Mtime: &d.Mtime, Touched: touched, Shown: d.Ctime}
	if d.Atime != 0 {
		r.Atime = &d.Atime
	}
	i := &meta.Inode{}
	t, at, err := c.do(ctx, "make", r, i, &x)
	if meta.CodeOf(err) == meta.Exists {
		if x.hold != 0 {
			c.mem.release(x.who, x.hold)
			x = extra{}
		}
		r.Name = conflictName(d.Name, ino) // see SaveDraft
		c.log.Error("another machine made something of the same name while this one was cut off: this one's folder is kept under another",
			"folder", d.Parent, "name", d.Name, "kept as", r.Name)
		t, at, err = c.do(ctx, "make", r, i, &x)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	switch meta.CodeOf(err) {
	case meta.OK:
	case meta.Stale, meta.NoBucket, meta.Invalid, meta.NotDir, meta.TooBig, meta.Exists:
		c.log.Warn("a folder can't be saved and is dropped, with what is in it", "folder", d.Parent, "name", d.Name, "error", err)
		m.dropDraft(d)
		delete(m.holds.attrs, ino)
		fallthrough
	default:
		if x.hold != 0 {
			go m.release(x.who, x.hold)
		}
		return err
	}
	m.dropDraft(m.draftDir(ino))
	if at != 0 && m.takes(t) && i.Version == at && !m.changedAfter(meta.InodeKey(ino), at) && m.folders[ino] == nil {
		m.folder(ino).whole = true // what is in it so far are drafts
	}
	if x.held && m.id == x.who {
		m.grant(ino, x.hold)
		return nil
	}
	// Somebody else may get to see it. All made in it so far has to be there by
	// then: whoever has to give the folder above waits for that.
	if len(m.holds.names[ino]) == 0 {
		if x.hold != 0 {
			go m.release(x.who, x.hold)
		}
		return nil
	}
	late := m.holds.late[d.Parent]
	if late == nil {
		late = map[uint64]bool{}
		m.holds.late[d.Parent] = late
	}
	late[ino] = true
	go func() {
		m.settleSoon(ino)
		m.mu.Lock()
		if delete(late, ino); len(late) == 0 {
			delete(m.holds.late, d.Parent)
		}
		m.mu.Unlock()
		if x.hold != 0 { // it can have been given, and the answer lost
			m.release(x.who, x.hold)
		}
	}()
	return nil
}

// settleSoon saves all in a folder, and gives up after a while.
func (m *memory) settleSoon(dir uint64) bool {
	end := time.Now().Add(holdGive)
	for try := 0; m.settleDir(m.c.ctx, dir) != nil; try++ {
		if time.Now().After(end) || wait(m.c.ctx, try) != nil {
			m.c.log.Warn("others can see a folder before all files made here are in it", "folder", dir)
			return false
		}
	}
	return true
}

// settleLate saves what is in folders in this one that others could see, but for
// this one's hold.
func (m *memory) settleLate(ctx context.Context, dir uint64) (err error) {
	m.mu.Lock()
	var l []uint64
	for ino := range m.holds.late[dir] {
		l = append(l, ino)
	}
	m.mu.Unlock()
	for _, ino := range l {
		err = errors.Join(err, m.settleDir(ctx, ino))
	}
	return err
}
