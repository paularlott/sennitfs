package client

import (
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// The kernel of a machine with a mount can keep names and attributes as well, and
// then needn't ask the mount for them. It may have them for long only while this
// client knows them too: then it can be told to forget them, when another client
// changes them as when contact to the masters is lost.

// KeepsFor is for how long it may, without asking again. It is not for ever, in
// case the mount hangs and can't tell it anything.
const KeepsFor = 10 * time.Minute

// Known is a name in a folder, or without a name a file's attributes.
type Known struct {
	Ino  uint64
	Name string
}

// Keeps says whether a file's name and attributes, as they are in memory here,
// can be kept until OnStale or OnTouched tells otherwise.
//
// Of a folder it can only be the attributes. To have the kernel forget its name
// takes it away from programs that are in there.
func (c *Client) Keeps(ino uint64) (at Known, name, attrs bool) {
	k := c.KeepsAll([]uint64{ino})[0]
	return k.At, k.Name, k.Attrs
}

// Kept is an answer of Keeps.
type Kept struct {
	At          Known
	Name, Attrs bool
}

// KeepsAll is Keeps for several files.
func (c *Client) KeepsAll(inos []uint64) []Kept {
	l, m := make([]Kept, len(inos)), c.mem
	if m == nil || c.cfg.OnStale == nil {
		return l
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.good() {
		for n, ino := range inos {
			l[n].At, l[n].Name, l[n].Attrs = m.kernelKeeps(ino)
		}
	}
	return l
}

// kernelKeeps is with m.mu held, while the lease is good.
func (m *memory) kernelKeeps(ino uint64) (at Known, name, attrs bool) {
	k := m.inodes[ino]
	if k == nil || m.stale(k) || m.holds.drafts[ino] != nil || m.holds.dirs[ino] != nil || m.holds.attrs[ino] != nil {
		return
	}
	at = Known{k.i.Parent, k.i.Name}
	if k.i.Kind == meta.Dir {
		return at, false, true
	}
	// Without its folder it wouldn't be found when that is forgotten.
	f := m.folders[k.i.Parent]
	if f == nil || f.names[k.i.Name].ino != ino {
		return
	}
	return at, true, true
}

// both are what the kernel may have of a file. m.mu is held, as for the others
// here.
func both(l []Known, k *known) []Known {
	l = append(l, Known{Ino: k.ino})
	if k.i.Kind != meta.Dir {
		l = append(l, Known{k.i.Parent, k.i.Name})
	}
	return l
}

func (m *memory) outdated(l []Known) {
	if len(l) > 0 {
		m.c.cfg.OnStale(l)
	}
}

// allOutdated is for when nothing that is known can be relied on any more.
func (m *memory) allOutdated() {
	if m.c.cfg.OnStale == nil {
		return
	}
	l := make([]Known, 0, 2*len(m.inodes))
	for _, k := range m.inodes {
		l = both(l, k)
	}
	m.outdated(l)
}

// folderOutdated is for a folder's files, before it is dropped.
func (m *memory) folderOutdated(ino uint64) {
	f := m.folders[ino]
	if f == nil || m.c.cfg.OnStale == nil {
		return
	}
	var l []Known
	for _, e := range f.names {
		if k := m.inodes[e.ino]; k != nil && k.i.Parent == ino {
			l = both(l, k)
		}
	}
	m.outdated(l)
}

// leased is called when the lease goes on, and sees that its end is noticed
// however silent everything is then.
func (m *memory) leased() {
	if m.c.cfg.OnStale == nil {
		return
	}
	d := m.until - watch.Now()
	if m.lapse == nil {
		m.lapse = time.AfterFunc(d, m.lapsed)
	} else {
		m.lapse.Reset(d)
	}
}

func (m *memory) lapsed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.id == 0 {
		return // all was forgotten
	}
	if d := m.until - watch.Now(); d > 0 {
		m.lapse.Reset(d)
		return
	}
	m.allOutdated()
}
