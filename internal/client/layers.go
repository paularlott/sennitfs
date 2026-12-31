package client

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A small change of a large chunk is stored on its own, as a layer on top: see
// meta.Piece. That is what databases and disks of virtual machines need, which
// change a few KB here and there and want each change stored at once.

const (
	layerPart   = 8        // up to this part of a piece is stored as a layer
	layerFrom   = 32 << 10 // smaller pieces are always stored whole
	layerChunk  = 64 << 10 // changes are put together in chunks of up to this
	foldLayers  = 64       // so many layers are made one chunk at once
	foldIdle    = 8        // and so many when the piece isn't changed any more
	foldAfter   = 5 * time.Second
	foldPause   = 3 // times as long as each of those took nothing is done
	foldAtOnce  = 4
	foldPending = 10_000
)

// FileChunk is what a file is cut in.
func (c *Client) FileChunk(ctx context.Context, i *meta.Inode) (int, error) {
	if i.ChunkSize != 0 {
		return int(i.ChunkSize), nil
	}
	return c.ChunkSize(ctx)
}

func (c *Client) bucketChunk(ctx context.Context, b *meta.Bucket) (int, error) {
	return c.FileChunk(ctx, &meta.Inode{ChunkSize: b.ChunkSize})
}

// cut is FileChunk for the number of a file. It never changes, so it is kept
// when nothing else of the file is known any more.
func (c *Client) cut(ctx context.Context, ino uint64) (int, error) {
	if i := c.mem.inode(ino); i != nil {
		return c.FileChunk(ctx, i)
	}
	c.mu.Lock()
	n, ok := c.cuts[ino]
	c.mu.Unlock()
	if !ok {
		i, err := c.Inode(ctx, ino)
		if err != nil {
			return 0, err
		}
		n = i.ChunkSize
		c.mu.Lock()
		if c.cuts == nil || len(c.cuts) >= 100_000 {
			c.cuts = map[uint64]uint32{}
		}
		c.cuts[ino] = n
		c.mu.Unlock()
	}
	return c.FileChunk(ctx, &meta.Inode{ChunkSize: n})
}

// partOf puts a piece's content from off on into p, which is all zeros. It gets
// only the chunks that show there, and with few only the blocks of them.
func (c *Client) partOf(ctx context.Context, pl *meta.Place, servers map[string]string, p []byte, off int, few bool) error {
	if len(pl.Piece.Layers) == 0 { // as nearly always
		if int(pl.Piece.Size) <= off || len(p) == 0 {
			return nil
		}
		b, at, err := c.some(ctx, pl.Piece.Hash, pl.Copies, servers, off, min(off+len(p), int(pl.Piece.Size)), int(pl.Piece.Size), few)
		if err == nil && off-at < len(b) {
			copy(p, b[off-at:])
		}
		return err
	}
	type get struct {
		h              meta.Hash
		copies         []meta.Copy
		from, to, size int // what is wanted of the chunk
		at             int // where b begins in it
		b              []byte
		err            error
	}
	var gets []*get
	want := func(h meta.Hash, copies []meta.Copy, from, to, size int) {
		if n := slices.IndexFunc(gets, func(g *get) bool { return g.h == h }); n >= 0 {
			g := gets[n]
			g.from, g.to, g.size = min(g.from, from), max(g.to, to), max(g.size, size)
			return
		}
		gets = append(gets, &get{h: h, copies: copies, from: from, to: to, size: size})
	}
	piece := &pl.Piece
	var over []Span // what layers cover, within p
	for n, l := range piece.Layers {
		from, to := max(int(l.Off), off), min(int(l.Off)+int(l.Len), off+len(p))
		if from < to {
			over = append(over, Span{Off: int64(from - off), Data: p[from-off : to-off]})
			var copies []meta.Copy
			if n < len(pl.Layers) {
				copies = pl.Layers[n]
			}
			at := int(l.At) - int(l.Off)
			want(l.Hash, copies, at+from, at+to, max(layerChunk, int(l.At)+int(l.Len)))
		}
	}
	base := int(piece.Size) > off && !covers(over, int64(min(int(piece.Size)-off, len(p))))
	if base {
		want(piece.Hash, pl.Copies, off, min(off+len(p), int(piece.Size)), int(piece.Size))
	}
	var wg sync.WaitGroup
	for n, g := range gets {
		if n == len(gets)-1 {
			g.b, g.at, g.err = c.some(ctx, g.h, g.copies, servers, g.from, g.to, g.size, few)
			break
		}
		wg.Go(func() { g.b, g.at, g.err = c.some(ctx, g.h, g.copies, servers, g.from, g.to, g.size, few) })
	}
	wg.Wait()
	of := map[meta.Hash]*get{}
	for _, g := range gets {
		if g.err != nil {
			return g.err
		}
		of[g.h] = g
	}
	if base {
		if g := of[piece.Hash]; off-g.at < len(g.b) {
			copy(p, g.b[off-g.at:])
		}
	}
	for _, l := range piece.Layers {
		from, to := max(int(l.Off), off), min(int(l.Off)+int(l.Len), off+len(p))
		if from < to {
			g := of[l.Hash]
			at := int(l.At) - int(l.Off) - g.at
			if at+to > len(g.b) {
				return &meta.Error{Code: meta.Internal, Text: "a changed part is beyond the end of its chunk"}
			}
			copy(p[from-off:to-off], g.b[at+from:])
		}
	}
	return nil
}

// fetch gets all chunks of a piece into the cache.
func (c *Client) fetch(ctx context.Context, pl meta.Place, servers map[string]string) {
	pl.Chunks(func(h meta.Hash, copies []meta.Copy) { c.chunk(ctx, h, copies, servers) })
}

// few says whether spans of a piece are to be stored as layers. left is how
// much of the file there was from the piece's start on.
func few(spans []Span, left, cs int64) bool {
	n, end := int64(0), max(min(left, cs), 0)
	for _, s := range spans {
		n += int64(len(s.Data))
		end = max(end, s.Off+int64(len(s.Data)))
	}
	return end > layerFrom && n*layerPart <= end && len(spans) <= foldLayers
}

// layers puts small changes together in chunks.
type layers struct {
	idxs   []uint64
	adds   []meta.Add
	in     []int // the block of each
	blocks []block
}

func (l *layers) add(idx uint64, spans []Span) {
	l.idxs = append(l.idxs, idx)
	for _, s := range spans {
		n := len(l.blocks) - 1
		if n < 0 || len(l.blocks[n].data)+len(s.Data) > layerChunk {
			l.blocks = append(l.blocks, block{})
			n++
		}
		b := &l.blocks[n]
		l.adds = append(l.adds, meta.Add{Idx: idx, Layer: meta.Layer{Off: uint32(s.Off), Len: uint32(len(s.Data)), At: uint32(len(b.data))}})
		l.in = append(l.in, n)
		b.data = append(b.data, s.Data...)
	}
}

func (l *layers) done() []meta.Add {
	for n := range l.blocks {
		l.blocks[n].hash = chunkstore.Sum(l.blocks[n].data)
	}
	for n := range l.adds {
		b := &l.blocks[l.in[n]]
		l.adds[n].Hash, l.adds[n].Size = b.hash, uint32(len(b.data))
	}
	return l.adds
}

// folds makes one chunk again of pieces with many layers: at once when they
// have too many, else when they aren't changed any more.
type folds struct {
	c     *Client
	slots chan struct{}

	mu      sync.Mutex
	pending map[pieceOf]time.Time // when it was changed
	busy    map[pieceOf]chan struct{}
	running bool
}

type pieceOf struct{ ino, idx uint64 }

func newFolds(c *Client) *folds {
	return &folds{c: c, slots: make(chan struct{}, foldAtOnce), pending: map[pieceOf]time.Time{}, busy: map[pieceOf]chan struct{}{}}
}

// note is told what pieces have after a change.
func (f *folds) note(ino uint64, cs int, l []meta.Layered) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range l {
		p := pieceOf{ino, x.Idx}
		if x.N >= foldLayers || x.Bytes > uint64(cs) {
			delete(f.pending, p)
			if f.busy[p] == nil {
				go f.c.fold(f.c.ctx, ino, x.Idx, 1)
			}
		} else if _, ok := f.pending[p]; x.N < foldIdle {
			delete(f.pending, p)
		} else if ok || len(f.pending) < foldPending {
			f.pending[p] = time.Now()
		}
	}
	if len(f.pending) > 0 && !f.running {
		f.running = true
		go f.run()
	}
}

func (f *folds) run() {
	t := time.NewTicker(foldAfter / 5)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-f.c.ctx.Done():
			return
		}
		f.mu.Lock()
		var l []pieceOf
		for p, at := range f.pending {
			if time.Since(at) >= foldAfter {
				l = append(l, p)
				delete(f.pending, p)
			}
		}
		f.mu.Unlock()
		slices.SortFunc(l, func(a, b pieceOf) int { return cmp.Or(cmp.Compare(a.ino, b.ino), cmp.Compare(a.idx, b.idx)) })
		for _, p := range l {
			began := time.Now()
			f.c.fold(f.c.ctx, p.ino, p.idx, 1) // if it fails it stays as it is
			select {                           // nobody waits for these, and somebody may for the disks
			case <-time.After(foldPause * time.Since(began)):
			case <-f.c.ctx.Done():
				return
			}
		}
		f.mu.Lock()
		if len(f.pending) == 0 {
			f.running = false
			f.mu.Unlock()
			return
		}
		f.mu.Unlock()
	}
}

// fold makes one chunk of a piece that has at least least layers. Changes made
// meanwhile stay on top of it, so nobody has to wait.
func (c *Client) fold(ctx context.Context, ino, idx uint64, least int) error {
	f, p := c.folds, pieceOf{ino, idx}
	for {
		f.mu.Lock()
		wait := f.busy[p]
		if wait == nil {
			f.busy[p] = make(chan struct{})
		}
		f.mu.Unlock()
		if wait == nil {
			break
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() {
		f.mu.Lock()
		close(f.busy[p])
		delete(f.busy, p)
		f.mu.Unlock()
	}()
	select {
	case f.slots <- struct{}{}:
		defer func() { <-f.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	r, _, err := c.pieces(ctx, ino, idx, 1, true)
	if err != nil || len(r.Places) == 0 || r.Places[0].Piece.Idx != idx || len(r.Places[0].Piece.Layers) < least {
		return err
	}
	pl := r.Places[0]
	data := make([]byte, pl.Piece.End())
	if err := c.part(ctx, pl, r.Servers, data, 0); meta.CodeOf(err) == meta.Changed {
		return nil // somebody else did
	} else if err != nil {
		return err
	}
	b := block{idx, chunkstore.Sum(data), data}
	req := &meta.Fold{Ino: ino, Idx: idx, Stamp: pl.Piece.Stamp, New: b.hash, Size: uint32(len(data))}
	for _, l := range pl.Piece.Layers {
		req.Upto = max(req.Upto, l.Seq)
	}
	err = c.commit(ctx, r.Inode.Bucket, []block{b}, func(s *stored) error {
		req.Receipts, req.Ticket = s.receipts, s.ticket
		var done meta.Folded
		_, _, err := c.do(ctx, "fold", req, &done, &extra{rely: s.rely})
		if err == nil {
			x := &foldedPiece{was: req.Stamp, upto: req.Upto, servers: s.servers,
				place: meta.Place{Piece: meta.Piece{Idx: idx, Hash: req.New, Size: req.Size, Stamp: done.Stamp}, Copies: copiesOf(s.receipts, req.New)}}
			c.large.folded(ino, x)
			c.mem.folded(ino, x)
		}
		return err
	})
	if meta.CodeOf(err) == meta.Changed {
		return nil // somebody else did
	}
	return err
}

// foldedPiece is a piece of which one chunk was made.
type foldedPiece struct {
	was, upto uint64     // the stamp it had, and the last of its layers that is in it
	place     meta.Place // without the layers added since
	servers   map[string]string
}

// on is where the content that r tells of is now. It says no if that can't be told,
// and what r says of the piece is no use any more. r stays as it is.
func (f *foldedPiece) on(r *meta.PiecesReply) (*meta.PiecesReply, bool) {
	n, ok := slices.BinarySearchFunc(r.Places, f.place.Piece.Idx, func(p meta.Place, idx uint64) int { return cmp.Compare(p.Piece.Idx, idx) })
	switch {
	case r.Inode.Data < f.upto:
		return nil, false // a change that is in the chunk isn't in r yet
	case !ok || r.Places[n].Piece.Stamp != f.was:
		// It is from after it, or was replaced since, and then has nothing older.
		return r, !ok || !slices.ContainsFunc(r.Places[n].Piece.Layers, func(l meta.Layer) bool { return l.Seq <= f.upto })
	case len(f.place.Copies) == 0:
		return nil, false
	}
	old, x := &r.Places[n], f.place
	for k, l := range old.Piece.Layers {
		if l.Seq <= f.upto {
			continue
		}
		if l.Off == 0 && l.Len >= x.Piece.Size {
			return nil, false // then nothing of the chunk is left
		}
		x.Piece.Layers = append(x.Piece.Layers, l)
		var copies []meta.Copy
		if k < len(old.Layers) {
			copies = old.Layers[k]
		}
		x.Layers = append(x.Layers, copies)
	}
	if len(x.Piece.Layers) == 0 {
		x.Piece.Stamp = 0
	} else if x.Piece.Stamp == 0 {
		x.Piece.Stamp = x.Piece.Layers[0].Seq // the first since, if that wasn't covered already
	}
	out := *r
	out.Places = slices.Clone(r.Places)
	out.Places[n] = x
	out.Servers = withServers(r.Servers, f.servers)
	return &out, true
}

// withServers is a map with more in it, or the same one if it has all.
func withServers(m, more map[string]string) map[string]string {
	for id, a := range more {
		if m[id] != a {
			m = maps.Clone(m)
			if m == nil {
				m = map[string]string{}
			}
			maps.Copy(m, more)
			break
		}
	}
	return m
}

func copiesOf(l []meta.Receipt, h meta.Hash) (out []meta.Copy) {
	for _, x := range l {
		if x.Hash == h {
			out = append(out, x.Copy)
		}
	}
	return out
}
