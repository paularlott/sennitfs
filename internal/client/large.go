package client

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// large is for reading files of more than smallPieces chunks, for which memory
// doesn't keep where their content is. It keeps that for the ones read lately,
// and for those read in order it fetches chunks before they are asked for.
type large struct {
	c     *Client
	slots chan struct{}

	mu      sync.Mutex
	files   map[uint64]*largeFile
	windows map[window]*largePlaces
	weight  int // of all windows
	asked   map[askedFor]*asking
	clock   uint64
}

// askedFor is a window of a file as it was when Data was this.
type askedFor struct {
	window
	data uint64
}

// asking is somebody asking for a window, for all who want it.
type asking struct {
	done chan struct{}
	r    *meta.PiecesReply
	err  error
}

// largeFile is how a file is being read, by several at once perhaps.
type largeFile struct {
	used  uint64
	heads []*head // the one used last is first
}

// head is one place where a file is being read in order.
type head struct {
	at      int64 // where the last read ended
	inOrder int64 // so many bytes were read in order before that
	from    int64 // where that began
	fetched uint64
}

// head returns the one that a read goes on with, or a new one.
func (f *largeFile) head(off, near int64) *head {
	for n, h := range f.heads {
		if d := off - h.at; d >= -near && d <= near {
			copy(f.heads[1:], f.heads[:n])
			f.heads[0] = h
			return h
		}
	}
	h := &head{at: off, from: off, inOrder: -1}
	if off == 0 {
		h.inOrder = 0 // most likely it goes on
	}
	if f.heads = slices.Insert(f.heads, 0, h); len(f.heads) > largeHeads {
		f.heads = f.heads[:largeHeads]
	}
	return h
}

// window is largeWindow pieces of a file, from the n times largeWindow-th.
type window struct{ ino, n uint64 }

// largePlaces is where a window's pieces are, for the content that r.Inode.Data
// names. That number changes with every change of the content.
type largePlaces struct {
	used   uint64
	at     time.Time // when that was
	r      *meta.PiecesReply
	weight int // about how many bytes it takes
}

// weigh is about how many bytes r takes.
func weigh(r *meta.PiecesReply) int {
	n := len(r.Places)
	for k := range r.Places {
		n += len(r.Places[k].Piece.Layers)
	}
	return n * placeBytes
}

// put keeps where a window's pieces are, unless something newer is known. Those
// not used for the longest go when all of them take too much. l.mu is held.
func (l *large) put(w window, r *meta.PiecesReply) {
	x := l.windows[w]
	if x == nil {
		x = &largePlaces{}
		if len(l.windows) >= largeWindows {
			l.dropOldest()
		}
		l.windows[w] = x
	} else if x.r.Inode.Data > r.Inode.Data {
		return
	}
	n := weigh(r)
	l.weight += n - x.weight
	l.clock++
	x.used, x.at, x.r, x.weight = l.clock, time.Now(), r, n
	for l.weight > l.most() && len(l.windows) > 1 {
		l.dropOldest()
	}
}

// most is how many bytes all windows may take.
func (l *large) most() int { return int(max(l.c.cfg.Remember/4, 16<<20)) }

func (l *large) dropOldest() {
	var oldest window
	least := ^uint64(0)
	for w, x := range l.windows {
		if x.used < least {
			oldest, least = w, x.used
		}
	}
	l.drop(oldest)
}

func (l *large) drop(w window) {
	if x := l.windows[w]; x != nil {
		l.weight -= x.weight
		delete(l.windows, w)
	}
}

// tidy drops what wasn't used for so long.
func (l *large) tidy(age time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for w, x := range l.windows {
		if time.Since(x.at) >= age {
			l.drop(w)
		}
	}
}

const (
	smallPieces  = 4   // up to here memory keeps them
	largeWindow  = 256 // pieces asked for at once
	largeWindows = 256
	largeFiles   = 256
	largeHeads   = 8
	largeAhead   = 16       // chunks, or
	largeBytes   = 16 << 20 // if that is more
	largeAtOnce  = 32
	largeStart   = 4   // for every quarter of a chunk read in order one is fetched ahead
	placeBytes   = 230 // about what a piece or a layer takes, with where its copies are
	largeShuffle = 2   // chunks: so far out of order reads can come, as several are on their way at once
)

func newLarge(c *Client) *large {
	return &large{c: c, slots: make(chan struct{}, largeAtOnce), files: map[uint64]*largeFile{}, windows: map[window]*largePlaces{}, asked: map[askedFor]*asking{}}
}

// file is with l.mu held.
func (l *large) file(ino uint64) *largeFile {
	f := l.files[ino]
	if f == nil {
		dropOldest(l.files, largeFiles, func(f *largeFile) uint64 { return f.used })
		f = &largeFile{}
		l.files[ino] = f
	}
	l.clock++
	f.used = l.clock
	return f
}

// dropOldest makes room for one more.
func dropOldest[K comparable, V any](m map[K]V, most int, used func(V) uint64) {
	if len(m) < most {
		return
	}
	var oldest K
	least := ^uint64(0)
	for k, v := range m {
		if u := used(v); u < least {
			oldest, least = k, u
		}
	}
	delete(m, oldest)
}

// places is Client.pieces for reading.
func (l *large) places(ctx context.Context, ino, first uint64, count, cs int, fresh bool) (*meta.PiecesReply, bool, error) {
	c := l.c
	var i *meta.Inode
	if c.mem != nil {
		i = c.mem.inode(ino) // as it is now, as long as the lease lasts
	}
	n := first / largeWindow
	if i == nil || i.Size <= uint64(smallPieces*cs) || // or a draft
		(first+uint64(count)-1)/largeWindow != n { // few reads are across two
		return c.pieces(ctx, ino, first, count, fresh)
	}
	w := window{ino, n}
	var mine *asking
	if !fresh {
		// The file was as i says when this read began, so what is newer than that is
		// as right to read. It is there when a change was made just now.
		l.mu.Lock()
		if x := l.windows[w]; x != nil && x.r.Inode.Data >= i.Data {
			l.clock++
			x.used, x.at = l.clock, time.Now()
			r := *x.r
			l.mu.Unlock()
			if r.Inode.Data == i.Data {
				r.Inode = i // its attributes may be newer
			}
			return &r, true, nil
		}
		// An answer that somebody waits for already does for this content too. If
		// they don't get one, this asks for itself.
		k := askedFor{w, i.Data}
		if a := l.asked[k]; a != nil {
			l.mu.Unlock()
			select {
			case <-a.done:
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
			if a.err == nil && a.r.Inode.Data >= i.Data {
				r := *a.r
				return &r, true, nil
			}
		} else {
			mine = &asking{done: make(chan struct{}), err: errors.New("not answered")}
			l.asked[k] = mine
			l.mu.Unlock()
			defer func() {
				l.mu.Lock()
				delete(l.asked, k)
				l.mu.Unlock()
				close(mine.done)
			}()
		}
	}
	r, remembered, err := c.pieces(ctx, ino, n*largeWindow, largeWindow, fresh)
	if mine != nil {
		mine.r, mine.err = r, err
	}
	if err == nil && !remembered {
		l.mu.Lock()
		l.put(w, r)
		l.mu.Unlock()
	}
	return r, remembered, err
}

// changed brings what is known of a file up to date with a change made here.
func (l *large) changed(ch *change) {
	parts := map[uint64]*change{} // by window
	part := func(idx uint64) *change {
		p := parts[idx/largeWindow]
		if p == nil {
			p = &change{i: ch.i, was: ch.was, s: ch.s}
			parts[idx/largeWindow] = p
		}
		return p
	}
	for _, b := range ch.blocks {
		p := part(b.idx)
		p.blocks = append(p.blocks, b)
	}
	for _, a := range ch.adds {
		p := part(a.Idx)
		p.adds = append(p.adds, a)
	}
	for _, idx := range ch.holes {
		p := part(idx)
		p.holes = append(p.holes, idx)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for w, x := range l.windows {
		if w.ino != ch.i.Ino || x.r.Inode.Data != ch.was {
			continue
		}
		if p := parts[w.n]; p != nil {
			l.replace(x, p.on(x.r))
		} else {
			r := *x.r
			r.Inode = ch.i
			x.r = &r
		}
	}
}

// replace is for a window whose places changed without being used. l.mu is held.
func (l *large) replace(x *largePlaces, r *meta.PiecesReply) {
	n := weigh(r)
	l.weight += n - x.weight
	x.r, x.weight = r, n
}

// folded brings it up to date after one chunk was made of a piece. Asking for the
// window again would be thousands of layers when files are changed here and there.
func (l *large) folded(ino uint64, f *foldedPiece) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := window{ino, f.place.Piece.Idx / largeWindow}
	x := l.windows[w]
	if x == nil {
		return
	}
	r, ok := f.on(x.r)
	if !ok {
		l.drop(w)
		return
	}
	l.replace(x, r)
}

// follow notes a read, and says whether what is near it isn't expected to be read
// next. The head it returns has nothing in order then, or little. l.mu is held.
func (l *large) follow(ino uint64, off, n int64, cs int) (h *head, few bool) {
	h = l.file(ino).head(off, int64(largeShuffle*cs))
	h.at, h.from = max(h.at, off+n), min(h.from, off)
	if h.inOrder < 0 { // it is somewhere else
		h.inOrder = 0
		return h, true
	}
	h.inOrder = min(h.inOrder+n, h.at-h.from) // the same once more isn't more
	// Reads anywhere in a file that isn't very large are all near some head. They
	// aren't in order if most of what they went over wasn't read.
	if h.at-h.from > 2*h.inOrder+int64(largeShuffle*cs) {
		h.at, h.from, h.inOrder, h.fetched = off+n, off, 0, 0
		return h, true
	}
	return h, h.inOrder < min(wholeFrom, int64(cs))
}

// ranged is follow for part of a file that somebody asks for by itself, without a
// memory of files: a range over S3.
func (l *large) ranged(i *meta.Inode, off, n int64, cs int) (few bool) {
	if i.Size <= partFrom || n <= 0 || n >= min(wholeFrom, int64(cs)) {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, few = l.follow(i.Ino, off, n, cs)
	return few
}

// read notes a read, and fetches what comes next when the file is read in order.
// If it isn't, it returns true.
func (l *large) read(ino uint64, off int64, n, cs int, r *meta.PiecesReply) (few bool) {
	if l.c.mem == nil {
		return l.ranged(r.Inode, off, int64(n), cs)
	}
	if r.Inode.Size <= aheadSize || n <= 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	h, few := l.follow(ino, off, int64(n), cs)
	if h.inOrder == 0 {
		return few
	}
	far := min(h.inOrder*largeStart/int64(cs), max(largeAhead, largeBytes/int64(cs)), l.c.cfg.CacheBytes/4/int64(cs))
	now := uint64(h.at-1) / uint64(cs)
	for _, p := range r.Places {
		idx := p.Piece.Idx
		if idx <= max(now, h.fetched) || idx > now+uint64(far) {
			continue
		}
		select {
		case l.slots <- struct{}{}:
		default:
			return few // at the next one
		}
		h.fetched = idx
		go func() {
			defer func() { <-l.slots }()
			ctx, cancel := l.c.patience(l.c.ctx)
			defer cancel()
			l.c.fetch(ctx, p, r.Servers)
		}()
	}
	return few
}
