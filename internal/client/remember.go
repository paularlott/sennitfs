package client

import (
	"context"
	"errors"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// memory keeps files' attributes, folders' entries and where small files'
// content is, for as long as the lease lasts: see package watch. What others
// change is heard of a moment after they made it.
//
// What is known has the number of the log entry up to which it is known. News
// can come in any order: by the answers to requests that were on their way at
// once, and by the active master's reports. seen has the newest change heard of
// each key, for long enough that no answer from before one can come after it is
// gone.
type memory struct {
	c *Client

	mu      sync.Mutex
	on      bool          // somebody uses it: keep the lease
	kick    chan struct{} // to begin
	left    chan struct{} // closed once the lease is given back, after the client's end
	used    time.Duration // last
	id      uint64        // as a watcher
	ack     uint64
	until   time.Duration // the lease
	lapse   *time.Timer   // at its end: see kept.go
	era     uint64        // counts up when all is forgotten
	gen     uint64        // counts up when seen is
	genAt   time.Duration
	seen    map[string]uint64
	older   map[string]uint64
	inodes  map[uint64]*known
	folders map[uint64]*folder
	size    int64             // about how much memory all that takes
	forgot  map[uint64]uint64 // folder: what is in it and known only up to before this entry doesn't count
	servers map[string]string // as last heard: most files' are the same
	buckets []*meta.Bucket    // nil: not known
	holds   holds
	keep    keeping
	nearby  map[uint64]bool // files whose places are being asked for with another's

	recent node  // of all inodes and folders: next is what was used last. See recent.go
	peak   int64 // the largest size since the maps were made
	tidyAt time.Duration

	// The folder where a name wasn't known last, how many were found there since,
	// and how many folders before it had that go well.
	miss    uint64
	found   int
	missRun int

	// attempts is cancelled, and made anew, when this client holds folders under
	// another number.
	attempts context.Context
	renumber context.CancelFunc
}

type known struct {
	node
	i      *meta.Inode // never changed
	at     uint64
	places *meta.PiecesReply // all of its content, when its inode's Data is i's
}

type folder struct {
	node
	names map[string]entry
	whole bool // a name that isn't here isn't in the folder
	asked int  // names that weren't known
	read  int  // files whose places weren't known
}

type entry struct {
	ino uint64 // 0: there is none
	at  uint64
}

// unknown is the ino of a name that changed in a folder that is known as a whole
// otherwise. There is no such file.
const unknown = ^uint64(0)

// token is taken before a request, for its answer.
type token struct{ era, gen uint64 }

const (
	seenFor  = 3 * time.Second
	idleStop = 10 * time.Second
	missRuns = 8
	listMost = 5000 // names in a folder that is listed from memory
	nearLook = 200  // names to go through for files to ask about with another
)

func newMemory(c *Client) *memory {
	m := &memory{c: c, kick: make(chan struct{}, 1), left: make(chan struct{}), holds: newHolds(), nearby: map[uint64]bool{}}
	m.forget()
	m.seen, m.older = map[string]uint64{}, map[string]uint64{}
	m.attempts, m.renumber = context.WithCancel(c.ctx)
	go m.run()
	return m
}

// forget drops everything. m.mu is held, but by newMemory.
func (m *memory) forget() {
	m.allOutdated()
	m.era++
	if m.peak >= returnFrom {
		go debug.FreeOSMemory()
	}
	m.inodes, m.folders, m.size, m.buckets = map[uint64]*known{}, map[uint64]*folder{}, 0, nil
	m.recent.prev, m.recent.next, m.peak = &m.recent, &m.recent, 0
	m.forgot = map[uint64]uint64{}
	for _, f := range m.keep.files {
		f.id, f.doubt = 0, true
	}
	if f := m.c.cfg.OnForgot; f != nil {
		f()
	}
}

// is says who this is as a watcher from now on, 0 for none. m.mu is held.
func (m *memory) is(id uint64) {
	m.id, m.ack = id, 0
	if id == 0 {
		m.until = 0
	}
	m.holds.dirs, m.holds.tags = map[uint64]*held{}, map[uint64]uint64{}
	clear(m.holds.wants)
	m.forget()
}

// sessionNow is the session there is, 0 for none.
func (c *Client) sessionNow() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess == nil {
		return 0
	}
	return c.sess.id
}

// good says whether what is here can be used. m.mu is held.
func (m *memory) good() bool {
	now := watch.Now()
	m.used = now
	if !m.on {
		m.on = true
		select {
		case m.kick <- struct{}{}:
		default:
		}
	}
	return m.id != 0 && now < m.until
}

// begin is to be called before a request whose answer is to be kept. leased
// says that the master needn't make sure that it is still active.
func (m *memory) begin() (t token, who uint64, leased bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	leased = m.good()
	return token{m.era, m.gen}, m.id, leased
}

// attempt is the context for one attempt at a request, to be taken before begin.
// It is short, and ends when the master could keep the request waiting for a
// folder that this client itself holds, under another number by now.
func (m *memory) attempt(ctx context.Context) (context.Context, context.CancelFunc) {
	one, cancel := context.WithTimeout(ctx, 5*time.Second)
	if m == nil {
		return one, cancel
	}
	m.mu.Lock()
	all := m.attempts
	m.mu.Unlock()
	stop := context.AfterFunc(all, cancel)
	return one, func() { stop(); cancel() }
}

// still says whether the lease has lasted since begin.
func (m *memory) still(t token) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.good() && t.era == m.era
}

// takes says whether an answer can be kept. m.mu is held.
func (m *memory) takes(t token) bool { return m.id != 0 && t.era == m.era && t.gen+1 >= m.gen }

// note records a change to a key, and says whether it is news. m.mu is held.
func (m *memory) note(k string, at uint64) bool {
	if max(m.seen[k], m.older[k]) >= at {
		return false
	}
	m.seen[k] = at
	return true
}

// changedAfter says whether a key is known to have changed after an entry.
func (m *memory) changedAfter(k string, at uint64) bool { return max(m.seen[k], m.older[k]) > at }

func (m *memory) putInode(i *meta.Inode, at uint64) {
	if m.changedAfter(meta.InodeKey(i.Ino), at) || m.changedAfter(meta.HeldKey(i.Parent), at) || m.changedAfter(meta.HeldKey(i.Ino), at) {
		return
	}
	k := m.inodes[i.Ino]
	if k == nil {
		k = &known{node: node{ino: i.Ino}}
		m.inodes[i.Ino] = k
	} else if k.at > at {
		return
	}
	m.use(&k.node)
	if k.places != nil && (k.i == nil || k.i.Data != i.Data) {
		k.places = nil
	}
	k.i, k.at = i, at
	m.weigh(k)
}

// known returns what is known of a file, nil for nothing. m.mu is held.
func (m *memory) known(ino uint64) *known {
	k := m.inodes[ino]
	if k != nil {
		if m.stale(k) {
			m.dropInode(ino)
			return nil
		}
		m.use(&k.node)
	}
	return k
}

func (m *memory) stale(k *known) bool { return k.at < max(m.forgot[k.i.Parent], m.forgot[k.i.Ino]) }

func (m *memory) folder(ino uint64) *folder {
	f := m.folders[ino]
	if f == nil {
		f = &folder{node: node{ino: ino, folder: true, size: folderSize}, names: map[string]entry{}}
		m.folders[ino] = f
		m.size += folderSize
	}
	m.use(&f.node)
	return f
}

// listing returns what is known of a folder's names, nil for nothing.
func (m *memory) listing(ino uint64) *folder {
	f := m.folders[ino]
	if f != nil {
		m.use(&f.node)
	}
	return f
}

func (m *memory) putEntry(dir uint64, name string, ino, at uint64) {
	// The same name is under two keys: a folder's and anything else's.
	if m.changedAfter(meta.HeldKey(dir), at) || m.changedAfter(meta.EntryKey(dir, name, false), at) || m.changedAfter(meta.EntryKey(dir, name, true), at) {
		return
	}
	f := m.folder(dir)
	old, had := f.names[name]
	switch {
	case had && old.at > at:
	case ino == 0 && f.whole:
		m.dropName(f, name)
	default:
		m.putName(f, name, entry{ino, at})
	}
}

// inode returns a file, nil when it isn't known.
func (m *memory) inode(ino uint64) *meta.Inode {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.remembered(ino, m.good())
}

// remembered is inode with m.mu held, and whether the lease is good.
func (m *memory) remembered(ino uint64, good bool) *meta.Inode {
	if i := m.holds.drafts[ino]; i != nil {
		return m.over(i)
	}
	if good {
		if k := m.known(ino); k != nil {
			if m.holds.gone.inos[ino] != nil { // somebody has it open
				x := *k.i
				x.Unlinked = meta.Removed
				return &x
			}
			return m.over(k.i)
		}
	}
	return nil
}

// Remembered returns a file without asking for it, nil if it isn't known.
func (c *Client) Remembered(ino uint64) *meta.Inode { return c.mem.inode(ino) }

// RememberedAll is Remembered for several files.
func (c *Client) RememberedAll(inos []uint64) []*meta.Inode {
	l, m := make([]*meta.Inode, len(inos)), c.mem
	if m == nil {
		return l
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	good := m.good()
	for n, ino := range inos {
		l[n] = m.remembered(ino, good)
	}
	return l
}

// lookup returns what a name in a folder is. When that isn't known i is nil,
// and gone says whether it is known that there is none.
func (m *memory) lookup(dir uint64, name string) (i *meta.Inode, gone bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ino := m.holds.names[dir][name]; ino != 0 {
		return m.over(m.holds.drafts[ino]), false // a draft has one name
	}
	if m.holds.gone.names[dir][name] != nil {
		return nil, true
	}
	if x := m.draftDir(dir); x != nil {
		if name != ".." {
			return nil, true
		}
		return m.over(m.dir(x.Parent)), false
	}
	if !m.good() {
		return nil, false
	}
	d := m.known(dir)
	if d == nil {
		return nil, false
	}
	if name == ".." {
		if d.i.Kind != meta.Dir {
			return nil, false
		}
		if d.i.Parent == 0 {
			return m.over(d.i), false
		}
		if p := m.known(d.i.Parent); p != nil {
			return m.over(p.i), false
		}
		return nil, false
	}
	f := m.listing(dir)
	if f == nil {
		return nil, false
	}
	e, ok := f.names[name]
	if !ok && d.i.Parent == 0 && strings.HasPrefix(name, ".") {
		return nil, false // a bucket's snapshots aren't listed
	}
	if !ok || e.ino == 0 {
		return nil, ok || f.whole
	}
	if k := m.known(e.ino); k != nil {
		if dir == m.miss {
			m.found++
		}
		return m.over(k.i.As(dir, name)), false
	}
	return nil, false
}

// list returns part of a folder, as Client.ReadDir does, nil when not all of it
// is known. Large folders are left to the master, as all of it is sorted here.
func (m *memory) list(dir uint64, after string, most int) *meta.DirPage {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.listing(dir)
	if f == nil || !f.whole || len(f.names) > listMost || m.holds.waits(dir) || !m.good() || m.known(dir) == nil {
		return nil
	}
	l := make([]*meta.Inode, 0, len(f.names))
	for name, e := range f.names {
		if e.ino == 0 {
			continue
		}
		k := m.known(e.ino)
		if k == nil {
			return nil
		}
		if i := k.i.As(dir, name); i.EntryKey() > after {
			l = append(l, m.over(i))
		}
	}
	slices.SortFunc(l, func(a, b *meta.Inode) int { return strings.Compare(a.EntryKey(), b.EntryKey()) })
	p := &meta.DirPage{List: l}
	if len(l) > most {
		p.List, p.More = l[:most], true
	}
	return p
}

// missed notes that a name in a folder wasn't known, and says whether to ask for
// the whole folder, once: at the second one, or at the first when more were
// looked for in each of the last folders, as by a program that goes through all.
func (m *memory) missed(dir uint64) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.good() {
		return false
	}
	f := m.folder(dir)
	f.asked++
	if f.asked == 1 && dir != m.miss {
		if m.found >= 2 { // the first is the one that was asked for
			m.missRun++
		} else {
			m.missRun = 0
		}
		m.miss, m.found = dir, 0
		if m.missRun >= missRuns {
			f.asked++
		}
	}
	return !f.whole && f.asked == 2
}

// has says whether all names in a folder are known.
func (m *memory) has(dir uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.listing(dir)
	return f != nil && f.whole && m.good()
}

// lacks says whether all names in a folder are known, but not the folder.
func (m *memory) lacks(dir uint64) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.listing(dir)
	return f != nil && f.whole && m.good() && m.known(dir) == nil
}

// got keeps the answer to a request.
func (m *memory) got(t token, at uint64, fn func()) {
	if m == nil || at == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.takes(t) {
		fn()
		m.room()
	}
}

// listed keeps a listing of a whole folder.
func (m *memory) listed(t token, at, dir uint64, list []*meta.Inode) {
	m.got(t, at, func() {
		f := m.folder(dir)
		for _, i := range list {
			m.putInode(i, at)
			m.putEntry(dir, i.Name, i.Ino, at)
		}
		// Every change to its entries changes the folder.
		if m.changedAfter(meta.InodeKey(dir), at) {
			return
		}
		is := make(map[string]bool, len(list))
		for _, i := range list {
			if _, ok := f.names[i.Name]; !ok {
				return // newer news of it was dropped to make room
			}
			is[i.Name] = true
		}
		for n := range f.names {
			if !is[n] {
				m.dropName(f, n)
			}
		}
		f.whole = true
	})
}

// changed keeps what a change of this client's own did.
func (m *memory) changed(t token, r *meta.Reply) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if r == nil || r.Index == 0 {
		// It may have been made at an earlier attempt: whatever is here can be
		// from before.
		m.forget()
		return
	}
	keep := m.takes(t)
	if len(r.Changes) > 0 && !keep {
		// Its reports may have been given to who this was before.
		m.forget()
		keep = false
	}
	// Two passes: a name can be removed and made in one entry.
	for _, made := range []bool{false, true} {
		for _, x := range r.Changes {
			if (len(x.Val) > 0) != made {
				continue
			}
			kind, ino, name := meta.ParseKey(x.Key)
			if old := m.seen[string(x.Key)]; old > r.Index {
				continue
			}
			m.note(string(x.Key), r.Index)
			switch kind {
			case meta.KeyBucket:
				m.buckets = nil
			case meta.KeyHeld:
				m.forgetFolder(ino, r.Index)
			case meta.KeyInode:
				if !made {
					if k := m.inodes[ino]; k != nil && k.at <= r.Index {
						m.dropInode(ino)
					}
					m.dropFolder(ino)
					continue
				}
				i := &meta.Inode{}
				if meta.Decode(x.Val, i) != nil {
					m.dropInode(ino)
					continue
				}
				if keep {
					m.putInode(i, r.Index)
				}
			case meta.KeyEntry:
				if !keep {
					continue
				}
				if made {
					m.putEntry(ino, name, meta.EntryIno(x.Val), r.Index)
				} else {
					m.putEntry(ino, name, 0, r.Index)
				}
			}
		}
	}
	m.room()
}

// forgetFolder drops a folder and all in it, as known before an entry. The files
// go when they are looked at, as looking for them here would take long.
func (m *memory) forgetFolder(ino, at uint64) {
	m.folderOutdated(ino)
	m.dropFolder(ino)
	m.forgot[ino] = max(m.forgot[ino], at)
	if len(m.forgot) > 20_000 {
		for n, k := range m.inodes {
			if m.stale(k) {
				m.dropInode(n)
			}
		}
		clear(m.forgot)
	}
}

// madeFolder notes that a folder just made is empty.
func (m *memory) madeFolder(t token, i *meta.Inode, at uint64) {
	m.got(t, at, func() {
		if i.Version == at && !m.changedAfter(meta.InodeKey(i.Ino), at) && m.folders[i.Ino] == nil {
			m.folder(i.Ino).whole = true
		}
	})
}

// news deals with what came along with an answer that nothing older may be used
// after: see watch.News. who is the watcher it was for.
func (m *memory) news(who uint64, l []meta.Touched) {
	if m == nil || len(l) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.id != who {
		return // all was forgotten since
	}
	for i := range l {
		m.heard(&l[i])
	}
}

// heard deals with a report of changes. m.mu is held.
func (m *memory) heard(x *meta.Touched) {
	if x.Index <= m.ack {
		return
	}
	m.ack = x.Index
	if x.All {
		m.forget()
		return
	}
	for _, key := range x.Keys {
		kind, ino, name := meta.ParseKey(key)
		k := string(key)
		if f := m.c.cfg.OnTouched; f != nil && max(m.seen[k], m.older[k]) != x.Index {
			f(kind, ino, name)
		}
		if !m.note(k, x.Index) {
			continue // this client's own, or one heard before
		}
		switch kind {
		case meta.KeyBucket:
			m.buckets = nil
		case meta.KeyHeld:
			m.forgetFolder(ino, x.Index)
		case meta.KeyLock:
			m.lockEnded(ino)
		case meta.KeyJournal:
			if f := m.c.cfg.OnSealed; f != nil {
				f(ino, x.Index)
			}
		case meta.KeyInode:
			if k := m.inodes[ino]; k != nil && k.at < x.Index {
				m.dropInode(ino)
			}
		case meta.KeyEntry:
			f := m.folders[ino]
			if f == nil {
				continue
			}
			if e, ok := f.names[name]; ok && e.at >= x.Index {
				continue
			} else if f.whole {
				m.putName(f, name, entry{unknown, x.Index})
			} else if ok {
				m.dropName(f, name)
			}
		}
	}
}

// places returns where all of a file's content is, nil when that isn't known.
func (m *memory) places(ino uint64) *meta.PiecesReply {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.good() {
		return nil
	}
	k := m.known(ino)
	if k == nil || k.i.Kind != meta.File {
		return nil
	}
	if k.i.Size == 0 {
		return &meta.PiecesReply{Inode: k.i} // nothing is ever beyond the end
	}
	if k.places == nil || k.places.Inode.Data != k.i.Data {
		return nil
	}
	r := *k.places
	r.Inode = k.i
	return &r
}

// folded brings that up to date after one chunk was made of a piece.
func (m *memory) folded(ino uint64, f *foldedPiece) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.known(ino)
	if k == nil || k.places == nil {
		return
	}
	r, ok := f.on(k.places)
	if ok && !maps.Equal(m.servers, r.Servers) {
		ok = false
	}
	if !ok {
		k.places = nil
	} else {
		r.Servers = m.servers
		k.places = r
	}
	m.weigh(k)
}

// near returns small files in the same folder as one that is about to be read,
// whose places aren't known either: from the second file on that is read there,
// as the others are likely to follow. done is to be called after the answer.
func (m *memory) near(ino uint64) (l []uint64, done func()) {
	done = func() {}
	if m == nil {
		return nil, done
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.good() {
		return nil, done
	}
	k := m.inodes[ino]
	if k == nil || m.stale(k) {
		return nil, done
	}
	f := m.folders[k.i.Parent]
	if f == nil {
		return nil, done
	}
	if f.read++; f.read < 2 {
		return nil, done
	}
	looked := 0
	for _, e := range f.names {
		if looked++; looked > nearLook || len(l) == meta.MaxAlso {
			break
		}
		if e.ino == ino || m.nearby[e.ino] || m.holds.drafts[e.ino] != nil {
			continue
		}
		x := m.inodes[e.ino] // not known(), which would count as using it
		if x == nil || m.stale(x) || x.i.Kind != meta.File || x.i.Size == 0 || x.i.Size > aheadSize ||
			x.places != nil && x.places.Inode.Data == x.i.Data {
			continue
		}
		l = append(l, e.ino)
		m.nearby[e.ino] = true
	}
	return l, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, i := range l {
			delete(m.nearby, i)
		}
	}
}

// putPlaces keeps where a file's content is, if r has all of it.
func (m *memory) putPlaces(r *meta.PiecesReply, at uint64) {
	m.putInode(r.Inode, at)
	if k := m.known(r.Inode.Ino); k != nil && k.i.Data == r.Inode.Data && len(r.Places) <= smallPieces {
		if !maps.Equal(m.servers, r.Servers) {
			m.servers = r.Servers
		}
		x := *r
		x.Servers = m.servers // one for all takes much less memory
		k.places = &x
		m.weigh(k)
	}
}

// run keeps the lease while it is used.
func (m *memory) run() {
	defer close(m.left)
	ctx := m.c.ctx
	leave := func() {
		m.mu.Lock()
		id := m.id
		m.is(0)
		m.mu.Unlock()
		if id != 0 {
			lctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			m.c.cfg.Cluster.Watch(lctx, &meta.Watch{ID: id, Leave: true})
		}
	}
	var claims []meta.Held // what was held when the master didn't know this one any more
	for try := 0; ; {
		session := m.c.sessionNow()
		m.mu.Lock()
		m.idle()
		m.idleLocks()
		m.tidy()
		if watch.Now()-m.used > idleStop && len(m.inodes)+len(m.folders) == 0 {
			m.on = false // nothing to keep the lease for
		}
		on, r := m.on || len(m.holds.drafts)+len(m.holds.attrs)+len(m.holds.gone.queue)+m.keep.kept > 0, &meta.Watch{ID: m.id, Ack: m.ack, Session: session}
		if m.id == 0 {
			r.Holds = claims
		}
		m.mu.Unlock()
		if !on {
			leave()
			select {
			case <-m.kick:
				continue
			case <-ctx.Done():
				return
			}
		}
		asked := watch.Now()
		one, cancel := context.WithTimeout(ctx, 2*time.Second)
		w, err := m.c.cfg.Cluster.Watch(one, r)
		cancel()
		if ctx.Err() != nil {
			leave()
			return
		}
		if err != nil {
			var e *meta.Error
			if errors.As(err, &e) && e.Code == meta.NoWatcher {
				m.mu.Lock()
				claims = nil
				for tag, dir := range m.holds.tags {
					if !m.holds.dirs[dir].giving {
						claims = append(claims, meta.Held{Dir: dir, Tag: tag})
					}
				}
				m.is(0)
				m.mu.Unlock()
				continue
			}
			if again(err) {
				m.c.cfg.Cluster.Elsewhere()
			}
			wait(ctx, try)
			try++
			continue
		}
		try = 0
		m.c.readOnly.Store(&w.ReadOnly)
		m.mu.Lock()
		if w.ID != m.id {
			m.is(w.ID)
			for _, x := range claims {
				if slices.Contains(w.Held, x.Tag) {
					m.holds.dirs[x.Dir], m.holds.tags[x.Tag] = &held{tag: x.Tag, used: watch.Now()}, x.Dir
				}
			}
			claims = nil
			if len(m.holds.dirs) > 0 {
				m.renumber()
				m.attempts, m.renumber = context.WithCancel(ctx)
			}
		}
		for i := range w.Touched {
			m.heard(&w.Touched[i])
		}
		if w.Granted {
			m.until = asked + watch.Lease
			m.leased()
		}
		m.recalled(w.Recall)
		m.locksWanted(w.Locks)
		if now := watch.Now(); now-m.genAt > seenFor {
			m.gen, m.genAt = m.gen+1, now
			m.older, m.seen = m.seen, map[string]uint64{}
		}
		m.mu.Unlock()
		m.c.ahead.tidy(m.c.cfg.RememberAge)
		m.c.large.tidy(m.c.cfg.RememberAge)
	}
}
