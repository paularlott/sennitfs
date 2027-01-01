package client

import (
	"runtime/debug"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// What is remembered is in one list, by when it was used last: files, and folders
// with all their names as one. Up to Config.RememberMin all is kept. Above it, what
// wasn't used for a while goes, and there is never more than Config.Remember: what
// wasn't used for the longest time goes first. So after a backup went through everything, the memory it took is given
// back, and what is in use stays.

type node struct {
	prev, next *node
	used       time.Duration // about when, to usedStep
	ino        uint64
	size       int64
	folder     bool // or a file's attributes, or a folder's own
}

const (
	usedStep   = 200 * time.Millisecond
	tidyAtOnce = 20_000 // as everybody waits meanwhile
	tidyEvery  = time.Second
	returnFrom = 32 << 20

	// About what it takes in Go's memory, besides the strings. TestSizes compares.
	inodeSize  = 340
	folderSize = 480
	nameSize   = 56
	placesSize = 112
	placeSize  = 160
	layerSize  = 180
)

// weigh is to be called when what is known of a file has changed. m.mu is held.
func (m *memory) weigh(k *known) {
	i, was := k.i, k.size
	n := inodeSize + len(i.Name) + len(i.Target) + len(i.ETag) + len(i.Type) + len(i.Verf)
	for a, b := range i.Meta {
		n += nameSize + len(a) + len(b)
	}
	if k.places != nil {
		n += placesSize + placeSize*len(k.places.Places)
		for x := range k.places.Places {
			n += layerSize * len(k.places.Places[x].Piece.Layers)
		}
	}
	for a, b := range i.Tags {
		n += nameSize + len(a) + len(b)
	}
	k.size = int64(n)
	m.size += k.size - was
}

func (m *memory) putName(f *folder, name string, e entry) {
	if _, ok := f.names[name]; !ok {
		n := int64(nameSize + len(name))
		f.size += n
		m.size += n
	}
	f.names[name] = e
}

func (m *memory) dropName(f *folder, name string) {
	if _, ok := f.names[name]; ok {
		n := int64(nameSize + len(name))
		f.size -= n
		m.size -= n
		delete(f.names, name)
	}
}

// use puts a node first, also a new one. m.mu is held.
func (m *memory) use(n *node) {
	now := m.used
	if n.prev != nil {
		if now-n.used < usedStep {
			return // near enough
		}
		n.prev.next, n.next.prev = n.next, n.prev
	}
	n.used = now
	h := &m.recent
	n.prev, n.next = h, h.next
	h.next.prev = n
	h.next = n
}

func unlist(n *node) {
	if n.prev != nil {
		n.prev.next, n.next.prev = n.next, n.prev
		n.prev, n.next = nil, nil
	}
}

func (m *memory) dropInode(ino uint64) {
	if k := m.inodes[ino]; k != nil {
		unlist(&k.node)
		m.size -= k.size
		delete(m.inodes, ino)
	}
}

func (m *memory) dropFolder(ino uint64) {
	if f := m.folders[ino]; f != nil {
		unlist(&f.node)
		m.size -= f.size
		delete(m.folders, ino)
	}
}

// dropOldest drops what wasn't used for the longest time. m.mu is held.
func (m *memory) dropOldest() {
	n := m.recent.prev
	// What is older mustn't come back. No answer is on its way for that long.
	late := m.used-n.used < 3*seenFor
	recent := m.c.cfg.OnStale != nil && m.used-n.used < KeepsFor+usedStep
	if !n.folder {
		if late {
			k := meta.InodeKey(n.ino)
			m.seen[k] = max(m.seen[k], m.inodes[n.ino].at)
		}
		if recent {
			m.outdated(both(nil, m.inodes[n.ino]))
		}
		m.dropInode(n.ino)
		return
	}
	if late {
		for name, e := range m.folders[n.ino].names {
			k := meta.EntryKey(n.ino, name, false)
			m.seen[k] = max(m.seen[k], e.at)
		}
	}
	if recent {
		m.folderOutdated(n.ino)
	}
	m.dropFolder(n.ino)
}

// room makes room. m.mu is held.
func (m *memory) room() {
	m.peak = max(m.peak, m.size)
	for m.size > m.c.cfg.Remember && m.recent.prev != &m.recent {
		m.dropOldest()
	}
}

// tidy drops what wasn't used for a while when there is much, some at a time,
// and then gives the memory back. m.mu is held.
func (m *memory) tidy() {
	now := watch.Now()
	if now < m.tidyAt {
		return
	}
	m.tidyAt = now + tidyEvery
	was := m.used
	m.used = max(was, now)
	defer func() { m.used = was }() // nobody used anything
	old := func() bool {
		n := m.recent.prev
		return m.size > m.c.cfg.RememberMin && n != &m.recent && now-n.used >= m.c.cfg.RememberAge
	}
	for n := 0; n < tidyAtOnce && old(); n++ {
		m.dropOldest()
	}
	if old() {
		m.tidyAt = now // the rest at once
		return
	}
	// Maps never get smaller by themselves.
	if m.peak >= returnFrom && m.size < m.peak/3*2 {
		inodes, folders := make(map[uint64]*known, len(m.inodes)), make(map[uint64]*folder, len(m.folders))
		for k, v := range m.inodes {
			inodes[k] = v
		}
		for k, v := range m.folders {
			folders[k] = v
		}
		m.inodes, m.folders, m.peak = inodes, folders, m.size
		go debug.FreeOSMemory()
	}
}
