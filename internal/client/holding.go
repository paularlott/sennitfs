package client

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// While this client holds a folder (see package watch), a file made in it is
// first a draft: it has its number and its name, and everybody here sees it, but
// the cluster hears of it only by SaveDraft, once, with its content and
// attributes. The user of this package keeps the content until then. It gives
// Config.Settle, by which a draft is saved when it is needed for anything else:
// another client asking for the folder, or a request here that isn't about
// drafts.

type held struct {
	tag    uint64
	giving bool // back: no more drafts
	used   time.Duration
}

type wanted struct {
	n     int
	since time.Duration
	not   time.Duration // before then
}

const (
	holdAfter  = 3                // made or removed in a folder within
	holdWithin = 10 * time.Second // so that going round a thousand folders counts too
	holdIdle   = 2 * time.Minute  // then it is given back: rsync makes folders long before what is in them
	holdBusy   = 10 * time.Second // or then when there are more than
	holdMany   = 25_000
	holdAgain  = 2 * time.Second  // between attempts for one folder, as others may want it too
	holdMost   = 50_000           // folders
	holdGive   = 10 * time.Second // the longest others are kept waiting
	holdRun    = 4                // folders one after another, and the next is held at the first file
	inosAtOnce = 4096
)

// holds is part of memory, and under its mutex. What isn't there after forget
// is only the right to make more drafts: those there are stay.
type holds struct {
	dirs       map[uint64]*held
	tags       map[uint64]uint64 // tag: folder
	asked      map[uint64]bool   // tags not answered yet: true once called back
	drafts     map[uint64]*meta.Inode
	names      map[uint64]map[string]uint64 // by folder; of drafts
	tried      map[uint64]bool              // drafts that may have been saved
	touched    map[uint64]int64             // by folder with drafts: when its content changed here last
	attrs      map[uint64]*dirAttrs         // of folders, to be saved
	saving     bool                         // somebody sees to those
	replaces   map[uint64]uint64            // by draft: the file in the cluster that it takes the place of
	placing    map[uint64]chan struct{}     // folders that are being saved: see draftdirs.go
	late       map[uint64]map[uint64]bool   // by folder: those in it that others can see, with drafts
	queue      []queued                     // folders to be saved
	newDirs    int                          // folders that are drafts
	savingDirs bool                         // somebody sees to the queue
	wants      map[uint64]*wanted
	run        int           // folders held since another wanted one back, or none was for a while
	runAt      time.Duration // the last
	tag        uint64
	ino        uint64 // the next to use
	end        uint64
	next       [][2]uint64 // more of them
	asking     bool
	gone       going // see removing.go
}

func newHolds() holds {
	return holds{dirs: map[uint64]*held{}, tags: map[uint64]uint64{}, asked: map[uint64]bool{}, drafts: map[uint64]*meta.Inode{},
		names: map[uint64]map[string]uint64{}, touched: map[uint64]int64{}, tried: map[uint64]bool{}, attrs: map[uint64]*dirAttrs{}, wants: map[uint64]*wanted{}, replaces: map[uint64]uint64{},
		placing: map[uint64]chan struct{}{}, late: map[uint64]map[uint64]bool{},
		gone: going{names: map[uint64]map[string]*removal{}, inos: map[uint64]*removal{}}}
}

// number returns the number for a new file, 0 when none is at hand. m.mu is held.
func (m *memory) number() uint64 {
	h := &m.holds
	if h.end-h.ino < inosAtOnce/2 && len(h.next) == 0 && !h.asking {
		h.asking = true
		go func() {
			r, err := do[meta.FirstIno](m.c, m.c.ctx, "inos", &meta.Inos{Count: inosAtOnce})
			m.mu.Lock()
			defer m.mu.Unlock()
			h.asking = false
			if err == nil {
				h.next = append(h.next, [2]uint64{r.First, r.First + inosAtOnce})
			}
		}()
	}
	if h.ino == h.end && len(h.next) > 0 {
		h.ino, h.end, h.next = h.next[0][0], h.next[0][1], h.next[1:]
	}
	if h.ino == h.end {
		return 0
	}
	h.ino++
	return h.ino - 1
}

func (m *memory) newTag() uint64 {
	m.holds.tag++
	m.holds.asked[m.holds.tag] = false
	return m.holds.tag
}

// granted notes a hold, or that it was called back already.
func (m *memory) granted(id, dir, tag uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.id != id {
		delete(m.holds.asked, tag)
		return // it was given to who this was before
	}
	m.grant(dir, tag)
}

// grant is with m.mu held.
func (m *memory) grant(dir, tag uint64) {
	h := &m.holds
	early := h.asked[tag]
	delete(h.asked, tag)
	h.dirs[dir] = &held{tag: tag, used: watch.Now()}
	h.tags[tag] = dir
	if early {
		h.dirs[dir].giving = true
		go m.giveBack(m.id, tag)
	}
}

// want is called for every file and folder made or removed the usual way, and holds the folder when
// there are many.
func (m *memory) want(dir uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, now := &m.holds, watch.Now()
	x, f := h.dirs[dir], m.folders[dir]
	if !m.good() || x == nil && len(h.dirs) >= holdMost || x != nil && (x.giving || f != nil && f.whole) {
		return
	}
	w := h.wants[dir]
	if w == nil || now >= w.not && (now-w.since > holdWithin || w.n >= holdAfter) { // or it was asked for, and is counted anew
		if len(h.wants) > 10_000 {
			clear(h.wants)
		}
		w = &wanted{since: now}
		h.wants[dir] = w
	}
	if w.n++; w.n != holdAfter || now < w.not {
		return
	}
	w.not = now + holdAgain
	if x != nil { // what is in it was forgotten
		go m.learn(m.c.ctx, dir, func() {})
		return
	}
	go m.hold(m.c.ctx, dir, m.newTag())
}

// hold asks for a folder, and for what is in it. It says whether it was given.
func (m *memory) hold(ctx context.Context, dir, tag uint64) bool {
	ctx, cancel := m.c.patience(ctx)
	defer cancel()
	x := extra{hold: tag}
	i := &meta.Inode{}
	t, at, err := m.c.do(ctx, "hold", &meta.Hold{Dir: dir}, i, &x)
	if err != nil || !x.held {
		m.release(x.who, tag) // it may have been given all the same
		return false
	}
	m.granted(x.who, dir, tag)
	m.mu.Lock()
	if now := watch.Now(); now-m.holds.runAt > holdBusy {
		m.holds.run, m.holds.runAt = 1, now
	} else {
		m.holds.run, m.holds.runAt = m.holds.run+1, now
	}
	m.mu.Unlock()
	m.learn(ctx, dir, func() { m.got(t, at, func() { m.putInode(i, at) }) })
	return true
}

// HoldNow holds a folder before the first file is made in it, if that went well
// with the last ones: a program goes through all of them. It says whether to try
// Draft again.
func (c *Client) HoldNow(ctx context.Context, dir uint64) bool {
	m := c.mem
	if m.noDrafts() {
		return false
	}
	m.mu.Lock()
	h, now := &m.holds, watch.Now()
	w := h.wants[dir]
	if !m.good() || (h.run < holdRun || now-h.runAt > holdBusy) && !m.removingNow() || h.dirs[dir] != nil || m.draftDir(dir) != nil ||
		len(h.dirs) >= holdMost || w != nil && now < w.not {
		m.mu.Unlock()
		return false
	}
	h.wants[dir] = &wanted{n: holdAfter, since: now, not: now + holdAgain}
	tag := m.newTag()
	m.mu.Unlock()
	return m.hold(ctx, dir, tag)
}

// learn asks for what mayDraft has to know of a folder. A listing says it all
// unless files are made there meanwhile, or it is a long one. Then only names
// that were looked up and not found are known to be free. have keeps what is had
// of the folder itself: after the names, which can take the room of all else.
func (m *memory) learn(ctx context.Context, dir uint64, have func()) {
	for try := range 3 {
		if p, err := m.c.listDir(ctx, dir, "", 2000); err != nil || p.More {
			break
		}
		m.mu.Lock()
		f := m.folders[dir]
		whole := f != nil && f.whole
		m.mu.Unlock()
		if whole || wait(ctx, try) != nil {
			break
		}
	}
	have()
	m.c.Inode(ctx, dir)
}

// giveBack saves the drafts in a folder and lets others have it.
func (m *memory) giveBack(id, tag uint64) {
	m.mu.Lock()
	dir := m.holds.tags[tag]
	m.mu.Unlock()
	m.settleSoon(dir)
	m.mu.Lock()
	if x := m.holds.dirs[dir]; x != nil && x.tag == tag {
		delete(m.holds.dirs, dir)
	}
	delete(m.holds.tags, tag)
	m.mu.Unlock()
	m.release(id, tag)
}

func (m *memory) release(id uint64, tags ...uint64) {
	for try := 0; try < 5; try++ { // it is over with the lease anyway
		m.mu.Lock()
		for _, tag := range tags {
			delete(m.holds.asked, tag)
		}
		same := m.id == id
		m.mu.Unlock()
		if !same {
			return
		}
		ctx, cancel := context.WithTimeout(m.c.ctx, time.Second)
		_, err := m.c.cfg.Cluster.Watch(ctx, &meta.Watch{ID: id, Release: tags, Quick: true})
		cancel()
		if err == nil {
			return
		}
	}
}

// recalled deals with what the master wants back. m.mu is held.
func (m *memory) recalled(l []uint64) {
	h := &m.holds
	if len(l) > 0 {
		h.run, h.gone.run = 0, 0
	}
	for _, tag := range l {
		dir, ok := h.tags[tag]
		if !ok {
			if _, asked := h.asked[tag]; asked {
				h.asked[tag] = true
			} else {
				go m.release(m.id, tag)
			}
			continue
		}
		if x := h.dirs[dir]; !x.giving {
			x.giving = true
			go m.giveBack(m.id, tag)
		}
	}
}

// idle gives back what isn't used any more. m.mu is held.
func (m *memory) idle() {
	now, most := watch.Now(), holdIdle
	if len(m.holds.dirs) > holdMany {
		most = holdBusy
	}
	for dir, x := range m.holds.dirs {
		if !x.giving && now-x.used > most && len(m.holds.names[dir]) == 0 && m.holds.attrs[dir] == nil {
			x.giving = true
			go m.giveBack(m.id, x.tag)
		}
	}
}

// draft returns one, nil for another file. m.mu is held.
func (m *memory) draft(ino uint64) *meta.Inode {
	i := m.holds.drafts[ino]
	return i
}

func (m *memory) noDrafts() bool { return m == nil || m.c.cfg.Settle == nil }

type savingKey struct{} // in the context of SaveDraft's own requests: the draft

// settle saves a draft, if it is one.
func (c *Client) settle(ctx context.Context, ino uint64) error {
	m := c.mem
	if m.noDrafts() || ctx.Value(savingKey{}) == ino {
		return nil
	}
	m.mu.Lock()
	i, x := m.holds.drafts[ino], m.holds.gone.inos[ino]
	m.mu.Unlock()
	if i == nil {
		return m.sent(ctx, x)
	}
	return m.settleDraft(ctx, ino)
}

// settleDraft saves a file, or a folder without what is in it.
func (m *memory) settleDraft(ctx context.Context, ino uint64) error {
	m.mu.Lock()
	dir := m.draftDir(ino) != nil
	m.mu.Unlock()
	if dir {
		return m.placed(ctx, ino)
	}
	return m.c.cfg.Settle(ctx, ino)
}

func (c *Client) settleName(ctx context.Context, dir uint64, name string) error {
	m := c.mem
	if m.noDrafts() {
		return nil
	}
	m.mu.Lock()
	ino, x := m.holds.names[dir][name], m.holds.gone.names[dir][name]
	m.mu.Unlock()
	if err := m.sent(ctx, x); err != nil || ino == 0 {
		return err
	}
	return m.settleDraft(ctx, ino)
}

// SettleDir saves a folder, all drafts in it, what was removed there, and its
// attributes.
func (c *Client) SettleDir(ctx context.Context, dir uint64) error { return c.mem.settleDir(ctx, dir) }

// settleDir saves a folder, all drafts in it, and its attributes.
func (m *memory) settleDir(ctx context.Context, dir uint64) error {
	if m.noDrafts() {
		return nil
	}
	if err := m.placed(ctx, dir); err != nil {
		return err
	}
	return errors.Join(m.settleDrafts(ctx, dir), m.settleLate(ctx, dir), m.settleAttrs(ctx, dir))
}

func (m *memory) settleDrafts(ctx context.Context, dir uint64) error {
	m.mu.Lock()
	l, x := slices.Collect(maps.Values(m.holds.names[dir])), m.holds.gone.last(dir)
	m.mu.Unlock()
	if err := m.sent(ctx, x); err != nil {
		return err
	}
	if len(l) == 0 {
		return nil
	}
	return each(l, func(ino uint64) error { return m.settleDraft(ctx, ino) })
}

// Draft makes a file here only. It returns nil when that can't be done, and the
// file is to be made the usual way.
func (c *Client) Draft(r *meta.Make) *meta.Inode {
	m := c.mem
	if m.noDrafts() || !meta.ValidName(r.Name) || c.Tight() { // it might not be possible to save it
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.mayDraft(r.Parent, r.Name) || !m.touchedNow(r.Parent) {
		return nil
	}
	ino := m.number()
	if ino == 0 {
		return nil
	}
	d := m.over(m.dir(r.Parent))
	now := time.Now().UnixNano()
	i := &meta.Inode{Ino: ino, Bucket: d.Bucket, Kind: meta.File, Mode: r.Mode & 07777, UID: r.UID, GID: r.GID,
		Mtime: now, Ctime: now, Parent: r.Parent, Name: r.Name, ChunkSize: d.ChunkSize}
	if d.Mode&02000 != 0 {
		i.GID = d.GID
	}
	m.putDraft(i)
	return i
}

// mayDraft says whether a name in a folder is free and this client's to give.
// m.mu is held.
func (m *memory) mayDraft(dir uint64, name string) bool {
	old, ok := m.mayName(dir, name)
	return ok && old == 0
}

// mayName says whether a name in a folder is this client's to give to a file,
// and which file in the cluster has it, 0 for none. m.mu is held.
func (m *memory) mayName(dir uint64, name string) (old uint64, ok bool) {
	if m.draftDir(dir) != nil { // nobody else can know of it
		return 0, m.good() && m.holds.names[dir][name] == 0
	}
	x := m.holds.dirs[dir]
	if x == nil || x.giving || !m.good() || m.holds.gone.inos[dir] != nil {
		return 0, false
	}
	x.used = watch.Now()
	d, f := m.known(dir), m.listing(dir)
	if d == nil || f == nil || m.holds.names[dir][name] != 0 || m.holds.gone.names[dir][name] != nil {
		return 0, false
	}
	e, had := f.names[name]
	if !had || e.ino == 0 {
		return 0, had || f.whole
	}
	// One with several names can be seen in folders that aren't held here, and has
	// one less at once when this name goes.
	k := m.known(e.ino)
	return e.ino, k != nil && k.i.Kind == meta.File && k.i.Links == 0 && k.i.Lock == nil
}

func (m *memory) putDraft(i *meta.Inode) {
	h := &m.holds
	h.drafts[i.Ino] = i
	if h.names[i.Parent] == nil {
		h.names[i.Parent] = map[string]uint64{}
	}
	h.names[i.Parent][i.Name] = i.Ino
	if d := m.draftDir(i.Parent); d != nil {
		x := *d
		x.Mtime = time.Now().UnixNano()
		x.Ctime = x.Mtime
		h.drafts[d.Ino] = &x
	}
	m.touch(i.Parent)
}

// waits says whether a folder has drafts, or names that were removed only here.
func (h *holds) waits(dir uint64) bool { return len(h.names[dir]) > 0 || len(h.gone.names[dir]) > 0 }

// touch notes that a folder's content changed here. That is kept for as long as
// it has drafts, or names to be removed: without, it would seem to have the time it had before, until
// they are saved. m.mu is held.
func (m *memory) touch(dir uint64) {
	if m.holds.waits(dir) {
		// Later than all it was shown to have, whatever the clocks say. Only a time
		// that was set to be in the future doesn't count any more.
		t := max(time.Now().UnixNano(), m.holds.touched[dir]+1)
		if i := m.dir(dir); i != nil && i.Mtime <= i.Ctime {
			t = max(t, i.Mtime+1)
		}
		m.holds.touched[dir] = t
	}
}

// touchedAt is the time that a folder is shown to have been changed at here. What
// is saved of it takes that along, as it would seem to change once more.
func (m *memory) touchedAt(dir uint64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.holds.touched[dir]
}

func (m *memory) dropDraft(i *meta.Inode) {
	h := &m.holds
	if i.Kind == meta.Dir {
		h.newDirs--
	}
	delete(h.drafts, i.Ino)
	delete(h.tried, i.Ino)
	delete(h.replaces, i.Ino)
	delete(h.names[i.Parent], i.Name)
	if len(h.names[i.Parent]) == 0 {
		delete(h.names, i.Parent)
		if !h.waits(i.Parent) {
			delete(h.touched, i.Parent)
		}
	}
}

// IsDraft says whether something is a file that is one. Folders that are see to
// themselves.
func (c *Client) IsDraft(ino uint64) bool {
	m := c.mem
	if m.noDrafts() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.holds.drafts[ino]
	return i != nil && i.Kind == meta.File
}

// RenameDraft gives a draft another name. A file that has it stays as it is in
// the cluster until the draft is saved, and is replaced by that. It says no when
// that has to be done the usual way, also when the cluster may have the draft
// under the old name.
// It must not be called while the draft is saved.
func (c *Client) RenameDraft(ino, dir uint64, name string) bool {
	m := c.mem
	if m.noDrafts() || !meta.ValidName(name) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.holds.drafts[ino]
	if i == nil || i.Kind != meta.File || m.holds.tried[ino] || m.holds.replaces[ino] != 0 {
		return false
	}
	old, ok := m.mayName(dir, name)
	if !ok || m.dir(dir).Bucket != i.Bucket || !m.touchedNow(dir) || !m.touchedNow(i.Parent) {
		return false
	}
	from := i.Parent
	m.dropDraft(i)
	x := *i
	x.Parent, x.Name, x.Ctime = dir, name, time.Now().UnixNano()
	m.putDraft(&x)
	if old != 0 {
		m.holds.replaces[ino] = old
	}
	m.touch(from)
	return true
}

// DropDraft removes a draft as if it had never been. It says no if the cluster
// may have it, or has the file it replaced, which would be back.
func (c *Client) DropDraft(ino uint64) bool {
	m := c.mem
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holds.tried[ino] || m.holds.replaces[ino] != 0 {
		return false
	}
	if i := m.holds.drafts[ino]; i != nil {
		m.dropDraft(i)
		m.touchedNow(i.Parent)
		m.touch(i.Parent)
	}
	return true
}

// extra is what goes with a change, and comes back.
type extra struct {
	rely *meta.Rely // chunks it uses that weren't uploaded for it: NeedChunks if they aren't stored well enough now
	hold uint64     // a tag, to hold the folder it is about
	held bool       // it was given
	who  uint64     // to this watcher
	sess uint64     // the session it was made in
	// done is called when it is made, before memory knows of it.
	done func()
}

// EmptyDraft makes a draft a file in the cluster without content, when there is no
// room for that. Then its folder can be listed, here and elsewhere. One that is
// to replace another file stays a draft, as that would be lost.
func (c *Client) EmptyDraft(ctx context.Context, ino uint64, mtime int64, attrs *meta.Attrs) (*meta.Inode, error) {
	c.mem.mu.Lock()
	old := c.mem.holds.replaces[ino]
	c.mem.mu.Unlock()
	if old != 0 {
		return nil, meta.Err(meta.Full)
	}
	return c.SaveDraft(ctx, ino, nil, mtime, attrs)
}

// SaveDraft makes a draft a file in the cluster, with this content and these
// attributes. If it fails, whether or not it is known to have, it is a draft
// still. One that can never be saved is none afterwards.
func (c *Client) SaveDraft(ctx context.Context, ino uint64, spans []Span, mtime int64, attrs *meta.Attrs) (*meta.Inode, error) {
	m := c.mem
	m.mu.Lock()
	d := m.holds.drafts[ino]
	again, old := m.holds.tried[ino], m.holds.replaces[ino]
	m.mu.Unlock()
	if d == nil {
		return c.WriteAttrs(ctx, ino, spans, mtime, attrs)
	}
	if err := m.placed(ctx, d.Parent); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.holds.tried[ino] = true
	m.mu.Unlock()
	cs, err := c.FileChunk(ctx, d)
	if err != nil {
		return nil, err
	}
	pieces := map[uint64][]byte{}
	end := int64(0)
	for _, s := range spans {
		end = max(end, s.Off+int64(len(s.Data)))
	}
	at := max(d.Ctime, shownAt(ctx))
	ctx = Shown(ctx, time.Unix(0, at))
	r := &meta.Make{Ino: ino, Parent: d.Parent, Name: d.Name, Kind: meta.File, Mode: d.Mode, UID: d.UID, GID: d.GID, Shown: at}
	// A large one is made empty and then filled. So is one that may have been
	// made before, as that could be with less than there is now. It stays a draft
	// until all is there, and who asks for it waits.
	// If it replaces another, that keeps the name until then.
	rest := end > 32*int64(cs) || again
	aside := ""
	if rest && old != 0 {
		aside = asideName(d.Name, ino)
		r.Name = aside
	} else {
		r.Replace = old
	}
	if !rest {
		ends := map[uint64]int{} // of each piece, as making them longer with each write is slow
		for _, s := range spans {
			for off, to := s.Off, s.Off+int64(len(s.Data)); off < to; {
				idx, in := uint64(off/int64(cs)), off%int64(cs)
				n := min(to-off, int64(cs)-in)
				ends[idx] = max(ends[idx], int(in+n))
				off += n
			}
		}
		own := map[uint64]bool{} // not a part of spans
		for _, s := range spans {
			for off, data := s.Off, s.Data; len(data) > 0; {
				idx, in := uint64(off/int64(cs)), int(off%int64(cs))
				n := min(len(data), cs-in)
				p := pieces[idx]
				if p == nil && in == 0 && n == ends[idx] {
					p = data[:n:n] // most often all there is
				} else {
					if !own[idx] {
						q := make([]byte, ends[idx])
						copy(q, p)
						p, own[idx] = q, true
					}
					copy(p[in:], data[:n])
				}
				pieces[idx] = p
				off, data = off+int64(n), data[n:]
			}
		}
		if len(spans) > 0 {
			r.Mtime = &mtime
		}
		if attrs != nil {
			set(&r.Mode, attrs.Mode)
			set(&r.UID, attrs.UID)
			set(&r.GID, attrs.GID)
			if attrs.Mtime != nil {
				r.Mtime = attrs.Mtime
			}
			r.Atime = attrs.Atime
		}
	}
	if r.Mtime == nil {
		r.Mtime = &d.Mtime
	}
	var blocks []block
	for _, idx := range slices.Sorted(maps.Keys(pieces)) {
		b := block{idx, chunkstore.Sum(pieces[idx]), pieces[idx]}
		blocks = append(blocks, b)
		r.Swaps = append(r.Swaps, meta.Swap{Idx: idx, New: b.hash, Size: uint32(len(b.data))})
	}
	i := &meta.Inode{}
	for {
		err = c.commit(ctx, d.Bucket, blocks, func(s *stored) error {
			r.Receipts, r.Ticket = s.receipts, s.ticket
			r.Touched = m.touchedAt(d.Parent)
			t, at, err := c.do(ctx, "make", r, i, &extra{rely: s.rely})
			if err == nil && len(blocks) > 0 {
				c.mem.got(t, at, func() {
					c.mem.putPlaces(rewritten(&meta.PiecesReply{ChunkSize: uint32(cs)}, i, blocks, s), at)
				})
			}
			return err
		})
		if meta.CodeOf(err) != meta.Exists || r.Name == conflictName(d.Name, ino) {
			break
		}
		// Only after the hold was lost without being called back, as this
		// machine was cut off: another made one of this name meanwhile. Both stay.
		r.Name = conflictName(d.Name, ino)
		c.conflict(d, r.Name)
	}
	if err == nil && rest && (len(spans) > 0 || attrs != nil) {
		i, err = c.WriteAttrs(context.WithValue(ctx, savingKey{}, ino), ino, spans, mtime, attrs)
	}
	if err == nil && aside != "" && i.Name == aside {
		n := &meta.Rename{FromParent: d.Parent, FromName: aside, ToParent: d.Parent, ToName: d.Name, Only: old, Touched: m.touchedAt(d.Parent)}
		i = &meta.Inode{}
		if _, _, err = c.do(ctx, "rename", n, i, nil); meta.CodeOf(err) == meta.Exists {
			n.ToName = conflictName(d.Name, ino)
			c.conflict(d, n.ToName)
			_, _, err = c.do(ctx, "rename", n, i, nil)
		}
	}
	switch meta.CodeOf(err) {
	case meta.OK:
	case meta.Stale, meta.NoBucket, meta.Invalid, meta.NotDir, meta.TooBig, meta.Exists:
		m.mu.Lock()
		if x := m.holds.drafts[ino]; x != nil { // it never will be
			m.dropDraft(x)
		}
		m.mu.Unlock()
		return nil, err
	default:
		return nil, err
	}
	m.mu.Lock()
	if x := m.holds.drafts[ino]; x != nil {
		m.dropDraft(x)
	}
	m.mu.Unlock()
	return i, nil
}

func (c *Client) conflict(d *meta.Inode, name string) {
	c.log.Error("another machine made a file of the same name while this one was cut off: this one's is kept under another",
		"folder", d.Parent, "name", d.Name, "kept as", name)
}

func conflictName(name string, ino uint64) string {
	return fmt.Sprintf("%s.conflict-%d", short(name), ino)
}

// asideName is for a file that is there in part, and is to replace another.
func asideName(name string, ino uint64) string {
	return fmt.Sprintf(".%s.new-%d", short(name), ino)
}

func short(name string) string {
	s := name[:min(len(name), 200)]
	for !utf8.ValidString(s) && utf8.ValidString(name) {
		s = s[:len(s)-1]
	}
	return s
}

func set[T any](to *T, v *T) {
	if v != nil {
		*to = *v
	}
}
