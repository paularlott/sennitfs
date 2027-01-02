package client

import (
	"cmp"
	"container/list"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	mrand "math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/timing"
)

// chunkCache keeps the chunks used last. A chunk never changes, so what is here
// is never out of date.
type chunkCache struct {
	getting map[meta.Hash]chan struct{} // closed when it was got, or not
	mu      sync.Mutex
	max     int64
	size    int64
	lru     *list.List
	m       map[blockOf]*list.Element
}

type cached struct {
	h    blockOf
	b    []byte
	used time.Time
}

// blockOf is a block of a chunk, or with whole all of it.
type blockOf struct {
	h meta.Hash
	n int
}

const (
	whole = -1
	// cachedRoom is about what the memory's own list takes for each.
	cachedRoom = 250
)

// want returns a chunk, or nil and what to call after getting it. Others who
// want it wait for that.
func (c *chunkCache) want(ctx context.Context, h meta.Hash) ([]byte, func()) {
	for {
		if b := c.get(h); b != nil {
			return b, nil
		}
		c.mu.Lock()
		if c.m[blockOf{h, whole}] != nil {
			c.mu.Unlock()
			continue
		}
		wait := c.getting[h]
		if wait == nil || ctx.Err() != nil {
			ch := make(chan struct{})
			if wait == nil {
				if c.getting == nil {
					c.getting = map[meta.Hash]chan struct{}{}
				}
				c.getting[h] = ch
			}
			c.mu.Unlock()
			return nil, func() {
				if wait == nil {
					c.mu.Lock()
					delete(c.getting, h)
					c.mu.Unlock()
					close(ch)
				}
			}
		}
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
}

// has says whether a chunk is here. Then it is, or was, stored in the cluster.
func (c *chunkCache) has(h meta.Hash) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[blockOf{h, whole}] != nil
}

// soon says whether all of a chunk is here, or is being got.
func (c *chunkCache) soon(h meta.Hash) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[blockOf{h, whole}] != nil || c.getting[h] != nil
}

func newChunkCache(max int64) *chunkCache {
	return &chunkCache{max: max, lru: list.New(), m: map[blockOf]*list.Element{}}
}

// roomy says whether there is room for what nobody asked for yet.
func (c *chunkCache) roomy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.size < c.max/2
}

func (c *chunkCache) get(h meta.Hash) []byte    { return c.block(h, whole) }
func (c *chunkCache) put(h meta.Hash, b []byte) { c.putBlock(h, whole, b) }

func (c *chunkCache) block(h meta.Hash, n int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[blockOf{h, n}]; ok {
		c.lru.MoveToFront(e)
		x := e.Value.(*cached)
		x.used = time.Now()
		return x.b
	}
	return nil
}

func (c *chunkCache) putBlock(h meta.Hash, n int, b []byte) {
	k := blockOf{h, n}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[k]; ok || int64(len(b)) > c.max {
		return
	}
	if cap(b) > len(b)+len(b)/8 {
		b = slices.Clone(b) // or it would hold on to more than is counted
	}
	c.m[k] = c.lru.PushFront(&cached{k, b, time.Now()})
	c.size += int64(len(b)) + cachedRoom
	for c.size > c.max {
		c.dropOldest()
	}
}

// dropOldest is with c.mu held.
func (c *chunkCache) dropOldest() {
	x := c.lru.Remove(c.lru.Back()).(*cached)
	delete(c.m, x.h)
	c.size -= int64(len(x.b)) + cachedRoom
}

// tidy drops what wasn't used for a time, until ctx ends. The memory goes back
// to the system by itself.
func (c *chunkCache) tidy(ctx context.Context, age time.Duration) {
	t := time.NewTicker(max(age/30, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
		for more := true; more; { // some at a time, as readers wait meanwhile
			c.mu.Lock()
			for n := 0; n < 1000 && more; n++ {
				if e := c.lru.Back(); e != nil && time.Since(e.Value.(*cached).used) > age {
					c.dropOldest()
				} else {
					more = false
				}
			}
			c.mu.Unlock()
		}
	}
}

// keep puts a chunk that is in the cluster into the caches.
func (c *Client) keep(h meta.Hash, b []byte) {
	c.cache.put(h, b)
	if c.disk != nil {
		c.disk.put(h, b)
	}
}

// chunk returns a chunk's content. It must not be changed.
func (c *Client) chunk(ctx context.Context, h meta.Hash, at []meta.Copy, servers map[string]string) ([]byte, error) {
	b, done := c.cache.want(ctx, h)
	if b != nil {
		return b, nil
	}
	defer done()
	if c.disk != nil {
		began := time.Now()
		if b := c.disk.get(h); b != nil {
			timing.Of("chunk from disk cache").Since(began)
			c.cache.put(h, b)
			return b, nil
		}
	}
	b, err := fromCopy(ctx, c, h, at, servers, func(ctx context.Context, a meta.Address) ([]byte, error) {
		defer timing.Of("chunk get").Since(time.Now())
		return c.cfg.Cluster.GetChunk(ctx, a, h) // which checks it
	})
	if err != nil {
		return nil, err
	}
	c.keep(h, b)
	return b, nil
}

// pieces returns where part of a file's content is. What is remembered can be
// wrong about that, though not about what the content is: then ask with fresh.
func (c *Client) pieces(ctx context.Context, ino, first uint64, count int, fresh bool) (r *meta.PiecesReply, remembered bool, err error) {
	return c.piecesNear(ctx, ino, first, count, fresh, true)
}

// piecesNear is pieces, and near says to ask about others in the folder as well.
// also are some of those to be asked about, up to meta.MaxAlso.
func (c *Client) piecesNear(ctx context.Context, ino, first uint64, count int, fresh, near bool, also ...uint64) (r *meta.PiecesReply, remembered bool, err error) {
	if err := c.settle(ctx, ino); err != nil {
		return nil, false, err
	}
	if !fresh {
		if r := c.mem.places(ino); r != nil {
			return r, true, nil
		}
	}
	r = &meta.PiecesReply{}
	q := &meta.QPieces{Ino: ino, First: first, Count: count, Also: also}
	if near && first == 0 && !fresh {
		var done func()
		q.Also, done = c.mem.near(ino)
		defer done()
	}
	t, at, err := c.query(ctx, "pieces", q, r)
	if err != nil {
		return nil, false, err
	}
	c.mem.got(t, at, func() {
		if first == 0 && uint64(count)*uint64(r.ChunkSize) >= r.Inode.Size {
			c.mem.putPlaces(r, at)
		} else {
			c.mem.putInode(r.Inode, at)
		}
		for _, f := range r.Also {
			c.mem.putPlaces(&meta.PiecesReply{Inode: f.Inode, ChunkSize: r.ChunkSize, Places: f.Places, Servers: r.Servers}, at)
		}
	})
	r.Also = nil
	return r, false, nil
}

// ReadAt reads part of a file, and returns the file as it was when read. It
// returns io.EOF when it reaches the end.
func (c *Client) ReadAt(ctx context.Context, ino uint64, p []byte, off int64) (int, *meta.Inode, error) {
	cs, err := c.cut(ctx, ino)
	if err != nil {
		return 0, nil, err
	}
	// The master says of so many pieces at most where they are, and what it leaves
	// out would look like holes.
	if int64(len(p)) <= int64(meta.MaxPieces)*int64(cs)-off%int64(cs) {
		return c.readAt(ctx, ino, cs, p, off)
	}
	for try := 0; ; try++ {
		var was *meta.Inode
		for n := 0; ; {
			at := off + int64(n)
			most := int64(meta.MaxPieces)*int64(cs) - at%int64(cs)
			m, i, err := c.readAt(ctx, ino, cs, p[n:min(int64(len(p)), int64(n)+most)], at)
			if err != nil && err != io.EOF {
				return 0, i, err
			}
			if was != nil && i.Data != was.Data { // not one version of the file
				if try >= 5 {
					return 0, i, &meta.Error{Code: meta.Changed, Text: "the file changed while it was read"}
				}
				break
			}
			was = i
			if n += m; err == io.EOF || n == len(p) {
				return n, i, err
			}
		}
	}
}

// readAt is for what is in meta.MaxPieces chunks.
func (c *Client) readAt(ctx context.Context, ino uint64, cs int, p []byte, off int64) (int, *meta.Inode, error) {
	if off == 0 {
		c.ahead.reading(ino)
	}
	first := uint64(off) / uint64(cs)
	last := (uint64(off) + uint64(max(len(p), 1)) - 1) / uint64(cs)
	few := false // others near it aren't expected to be read next
	for try, fresh := 0, false; ; try++ {
		r, remembered, err := c.large.places(ctx, ino, first, int(last-first+1), cs, fresh)
		if err != nil {
			return 0, nil, err
		}
		if try == 0 {
			few = c.large.read(ino, off, len(p), cs, r)
		}
		n, err := c.fill(ctx, r, p, off, cs, few)
		if err == nil {
			if off+int64(n) >= int64(r.Inode.Size) {
				return n, r.Inode, io.EOF
			}
			return n, r.Inode, nil
		}
		if ctx.Err() == nil && (remembered || meta.CodeOf(err) == meta.Changed && try < 200) {
			fresh = true
			continue
		}
		// The copies may have moved since, or a server just gone.
		if try >= 5 || ctx.Err() != nil {
			return 0, r.Inode, err
		}
		if wait(ctx, try+2) != nil {
			return 0, r.Inode, err
		}
	}
}

func (c *Client) fill(ctx context.Context, r *meta.PiecesReply, p []byte, off int64, cs int, few bool) (int, error) {
	n := int(min(int64(len(p)), max(int64(r.Inode.Size)-off, 0)))
	clear(p[:n])
	if n == 0 {
		return 0, nil
	}
	places := within(r.Places, uint64(off)/uint64(cs), uint64(off+int64(n)-1)/uint64(cs)) // r may have more than was asked for
	one := func(pl *meta.Place) error {
		start := int64(pl.Piece.Idx) * int64(cs) // of this piece
		from, to := max(off, start), min(off+int64(n), start+int64(cs))
		if start+int64(pl.Piece.End()) <= from {
			return nil // nothing but zeros
		}
		return c.partOf(ctx, pl, r.Servers, p[from-off:to-off], int(from-start), few)
	}
	last := len(places) - 1
	if last < 0 {
		return n, nil
	}
	if last == 0 {
		return n, one(&places[0])
	}
	errs := make(chan error, last)
	for k := range last {
		go func() { errs <- one(&places[k]) }()
	}
	err := one(&places[last])
	for range last {
		if e := <-errs; e != nil {
			err = e
		}
	}
	return n, err
}

// within is what there is of the pieces from first to last. l is in order.
func within(l []meta.Place, first, last uint64) []meta.Place {
	at := func(idx uint64) int {
		n, _ := slices.BinarySearchFunc(l, idx, func(p meta.Place, idx uint64) int { return cmp.Compare(p.Piece.Idx, idx) })
		return n
	}
	return l[at(first):at(last+1)]
}

// Reader reads length bytes of a file from off on, some chunks ahead. It fails
// with meta.Changed rather than mix two versions of the file.
func (c *Client) Reader(ctx context.Context, i *meta.Inode, off, length int64) io.ReadCloser {
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(c.stream(ctx, i, off, length, pw)) }()
	return &reader{pr, cancel}
}

type reader struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (r *reader) Close() error { r.cancel(); return r.PipeReader.Close() }

func (c *Client) stream(ctx context.Context, i *meta.Inode, off, length int64, w io.Writer) error {
	cs, err := c.FileChunk(ctx, i)
	if err != nil {
		return err
	}
	type block struct {
		b   []byte
		err error
	}
	const ahead = 6
	blocks := make(chan chan block, ahead)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	end := off + length
	few := c.mem == nil && c.large.ranged(i, off, length, cs)
	// Without a memory of files each chunk would ask where it is. This asks for
	// many at once, and if one isn't there any more, ReadAt finds it.
	type places struct {
		once sync.Once
		r    *meta.PiecesReply
	}
	read := func(l *places, first uint64, b []byte, at int64) (int, *meta.Inode, error) {
		l.once.Do(func() {
			n := min(uint64(end-1)/uint64(cs)-first+1, largeWindow)
			if r, _, err := c.pieces(ctx, i.Ino, first, int(n), false); err == nil {
				l.r = r
			}
		})
		if l.r != nil && l.r.Inode.Data == i.Data {
			if n, err := c.fill(ctx, l.r, b, at, cs, few); err == nil {
				return n, l.r.Inode, nil
			}
		}
		return c.ReadAt(ctx, i.Ino, b, at)
	}
	go func() {
		defer close(blocks)
		var l *places
		first := uint64(off / int64(cs))
		for at := off - off%int64(cs); at < end; at += int64(cs) {
			if idx := uint64(at / int64(cs)); l == nil || idx == first+largeWindow {
				l, first = &places{}, idx
			}
			l, first := l, first
			ch := make(chan block, 1)
			select {
			case blocks <- ch:
			case <-ctx.Done():
				return
			}
			go func() {
				at, to := max(at, off), min(at+int64(cs), end, int64(i.Size)) // no more of the first and last than is wanted
				b := make([]byte, max(to-at, 0))
				var n int
				var now *meta.Inode
				var err error
				if c.mem == nil {
					n, now, err = read(l, first, b, at)
				} else {
					n, now, err = c.ReadAt(ctx, i.Ino, b, at)
				}
				if err == io.EOF {
					err = nil
				}
				if err == nil && now.Data != i.Data {
					err = &meta.Error{Code: meta.Changed, Text: "the file changed while it was read"}
				}
				ch <- block{b[:n], err}
			}()
		}
	}()
	for ch := range blocks {
		b := <-ch
		if b.err != nil {
			return b.err
		}
		if _, err := w.Write(b.b); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// block is one chunk to store.
type block struct {
	idx  uint64
	hash meta.Hash
	data []byte
}

// stored is what a change to the metadata needs to refer to uploaded chunks.
type stored struct {
	receipts []meta.Receipt
	ticket   int64
	servers  map[string]string // the addresses of those they are from
	rely     *meta.Rely        // chunks that weren't uploaded
}

// advice is where chunks can be put, as the master said a moment ago.
type advice struct {
	*meta.Allocation
	at     time.Time
	asking bool
}

const (
	adviceNew  = time.Second // then it is asked for again
	adviceGood = 5 * time.Second
	small      = 64 << 10 // up to here a chunk is sooner uploaded than asked about
)

// advised returns where to put chunks of a bucket without asking first, nil
// when that isn't known.
func (c *Client) advised(bucket uint32) *meta.Allocation {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.advice[bucket]
	if a == nil || time.Since(a.at) > adviceGood {
		return nil
	}
	if time.Since(a.at) > adviceNew && !a.asking {
		a.asking = true
		go c.allocate(c.ctx, &meta.QAllocate{Bucket: bucket})
	}
	return a.Allocation
}

func (c *Client) allocate(ctx context.Context, q *meta.QAllocate) (*meta.Allocation, error) {
	asked := time.Now()
	q.Reserve = c.cfg.Kind == "master"
	a, err := ask[meta.Allocation](c, ctx, "allocate", q)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if meta.CodeOf(err) == meta.Full {
			c.room = roomSeen{at: asked, tight: asked, full: err}
		}
		delete(c.advice, q.Bucket)
		return nil, err
	}
	if len(q.Chunks) > 0 || a.Tight {
		c.room.at, c.room.full = asked, nil
	}
	if a.Tight {
		c.room.tight = asked
	}
	if c.advice == nil {
		c.advice = map[uint32]*advice{}
	}
	c.advice[q.Bucket] = &advice{Allocation: a, at: asked}
	return a, nil
}

const (
	// fullFor is how long chunk servers that say they are full are asked again. The
	// master hears of it from them within seconds, and then chooses others.
	fullFor   = 5 * time.Second
	roomFresh = 500 * time.Millisecond
	tightFor  = 30 * time.Second
)

// roomSeen is what is known of the room there is.
type roomSeen struct {
	at    time.Time // when that was asked
	full  error     // nil if there was some
	tight time.Time // when there was little or none last
}

// Tight says whether there was little or no room a moment ago.
func (c *Client) Tight() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.room.tight) < tightFor
}

// Room is to be asked before data is taken that can't be given back. It returns
// meta.Full when there is no room for more in a bucket. While there is plenty it
// asks nobody.
func (c *Client) Room(ctx context.Context, bucket uint32) error {
	if !c.Tight() {
		return nil
	}
	c.mu.Lock()
	r := c.room
	c.mu.Unlock()
	if time.Since(r.at) < roomFresh {
		return r.full
	}
	var h meta.Hash
	rand.Read(h[:])
	if _, err := c.allocate(ctx, &meta.QAllocate{Bucket: bucket, Chunks: []meta.Want{{Hash: h, Size: 1}}}); meta.CodeOf(err) == meta.Full {
		return err
	}
	return nil // whatever else is wrong is found out when it is saved
}

// unadvised forgets advice that turned out bad.
func (c *Client) unadvised(bucket uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.advice, bucket)
}

// ways says how a chunk gets to chunk servers: each of these is sent to the first,
// which passes it on to the others. Then this machine's network carries it once,
// and not for each copy. One on this machine is sent to directly, as that takes
// nothing of the network, and so are all with a small chunk, which is sooner there
// that way, and once something failed, as it may be the way between those two.
func (c *Client) ways(to []meta.Address, size, try int) (l [][]meta.Address) {
	var far []meta.Address
	for _, a := range to {
		if size <= small || try > 0 || c.here.is(a.Addr) {
			l = append(l, []meta.Address{a})
		} else {
			far = append(far, a)
		}
	}
	if len(far) > 0 {
		l = append(l, far)
	}
	return l
}

// store puts blocks on as many machines as the bucket asks for. force holds the
// hashes that have to be uploaded even if they seem to be there. With rely,
// chunks this server had to do with lately are taken to be stored, for the
// master to check with the change.
func (c *Client) store(ctx context.Context, bucket uint32, blocks []block, force map[meta.Hash]bool, rely bool) (*stored, error) {
	ctx, cancel := c.patience(ctx)
	defer cancel()
	type job struct {
		want   meta.Want
		data   []byte
		packed func() []byte // compressed when it is first needed, for all copies
	}
	var jobs []*job
	out := &stored{servers: map[string]string{}}
	seen := map[meta.Hash]bool{}
	quick := rely
	for _, b := range blocks {
		if len(b.data) > 0 && !seen[b.hash] {
			seen[b.hash] = true
			if rely && !force[b.hash] && c.cache.has(b.hash) {
				if out.rely == nil {
					out.rely = &meta.Rely{Bucket: bucket}
				}
				out.rely.Hashes = append(out.rely.Hashes, b.hash)
				continue
			}
			quick = quick && !force[b.hash] && len(b.data) <= small
			jobs = append(jobs, &job{want: meta.Want{Hash: b.hash, Size: uint32(len(b.data)), Force: force[b.hash]}, data: b.data, packed: sync.OnceValue(func() []byte {
				if c.cfg.Plain {
					return nil
				}
				defer timing.Of("compress").Since(time.Now())
				return chunkstore.Pack(b.data)
			})})
		}
	}
	var mu sync.Mutex
	var since time.Time // chunk servers say they are full, which the master may not know yet
	for try := 0; len(jobs) > 0; try++ {
		var a *meta.Allocation
		if quick && try == 0 {
			if v := c.advised(bucket); v != nil {
				a = &meta.Allocation{Ticket: v.Ticket}
				for _, j := range jobs {
					var l []meta.Address
					all := false
					if v.Demand != nil {
						l, all = v.Demand.Place(j.want.Hash, v.Servers, v.Copies, nil)
					} else {
						l = meta.Choose(j.want.Hash, v.Servers, v.Copies, nil)
						all = len(l) == v.Copies
					}
					if !all {
						a = nil
						break
					}
					a.Items = append(a.Items, meta.Placing{Servers: l})
				}
			}
		}
		if a == nil {
			q := &meta.QAllocate{Bucket: bucket}
			for _, j := range jobs {
				q.Chunks = append(q.Chunks, j.want)
			}
			var err error
			if a, err = c.allocate(ctx, q); err != nil {
				return nil, err
			}
		}
		if len(a.Items) != len(jobs) {
			return nil, errors.New("the master answered for other chunks")
		}
		if out.ticket == 0 {
			out.ticket = a.Ticket // the oldest one counts
		}
		var wg sync.WaitGroup
		failed := map[*job]bool{}
		var full error
		for n, j := range jobs {
			for _, to := range c.ways(a.Items[n].Servers, len(j.data), try) {
				select {
				case c.slots <- struct{}{}:
				case <-ctx.Done():
					wg.Wait()
					return nil, ctx.Err()
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-c.slots }()
					packed := j.packed()
					began := time.Now()
					var l []meta.Receipt
					var err error
					if len(to) > 1 {
						l, err = c.cfg.Cluster.PassChunk(ctx, to, j.want.Hash, j.data, packed)
					} else {
						l = make([]meta.Receipt, 1)
						if l[0], err = c.cfg.Cluster.PutChunk(ctx, to[0], j.want.Hash, j.data, packed); err != nil {
							l = nil
						}
					}
					timing.Of("chunk put").Since(began)
					mu.Lock()
					defer mu.Unlock()
					for n, rc := range l {
						j.want.Have = append(j.want.Have, rc.Copy)
						out.servers[to[n].ID] = to[n].Addr
						out.receipts = append(out.receipts, rc)
					}
					if len(l) < len(to) { // those after it weren't come to
						c.log.Warn("storing a chunk failed", "server", to[len(l)].ID, "error", err)
						failed[j] = true
						if meta.CodeOf(err) == meta.Full {
							full = err
						}
						j.want.Avoid = append(j.want.Avoid, to[len(l)].ID)
					}
				}()
			}
		}
		wg.Wait()
		jobs = slices.DeleteFunc(jobs, func(j *job) bool { return !failed[j] })
		if len(jobs) > 0 {
			c.unadvised(bucket)
			if full == nil {
				since = time.Time{}
			} else if since.IsZero() {
				since = time.Now()
			} else if time.Since(since) > fullFor {
				return nil, full
			}
			if try > 3 { // a server that failed may be back
				for _, j := range jobs {
					j.want.Avoid = nil
				}
			}
			if err := wait(ctx, try); err != nil {
				if full != nil {
					return nil, full
				}
				return nil, &meta.Error{Code: meta.Unavailable, Text: "chunks couldn't be stored on enough servers"}
			}
		}
	}
	for _, b := range blocks {
		if len(b.data) > 0 {
			c.keep(b.hash, b.data)
		}
	}
	return out, nil
}

// commit stores blocks and makes the change that refers to them, again if the
// master says some don't count.
func (c *Client) commit(ctx context.Context, bucket uint32, blocks []block, change func(*stored) error) error {
	force, began := map[meta.Hash]bool{}, time.Now()
	for try := 0; ; try++ {
		s, err := c.store(ctx, bucket, blocks, force, try == 0)
		if err != nil {
			return err
		}
		err = change(s)
		var e *meta.Error
		if !errors.As(err, &e) || e.Code != meta.NeedChunks {
			return err
		}
		// While servers come and go the copies can be gone, or their receipts too
		// old, by the time a master answers, and that several times in a row.
		if try >= 5 && (time.Since(began) > c.cfg.Patience || wait(ctx, try-5) != nil) {
			return err
		}
		for _, h := range e.Chunks {
			// One relied on may still be stored well enough, or nearly.
			force[h] = try > 0 || s.rely == nil || !slices.Contains(s.rely.Hashes, h)
		}
	}
}

// Span is data for one place in a file. It must not be changed any more, even
// after the write is over: it may be kept as a chunk.
type Span struct {
	Off  int64
	Data []byte
	room int // of the buffer that Data is a part of, once it is split
}

// WriteAt writes parts of a file, together if they are within 1000 chunks. When
// it returns, the change is on enough machines, and readers anywhere see it.
// Others may be writing other parts of the same chunks.
func (c *Client) WriteAt(ctx context.Context, ino uint64, spans []Span, mtime int64) (*meta.Inode, error) {
	return c.WriteAttrs(ctx, ino, spans, mtime, nil)
}

type shown struct{}

// Shown has WriteAttrs and SaveDraft give the file the time of change (ctime) that it
// was shown to have since. It would move a moment later otherwise, and programs such as
// git take a file for changed when it does.
func Shown(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, shown{}, at.UnixNano())
}

func shownAt(ctx context.Context) int64 {
	at, _ := ctx.Value(shown{}).(int64)
	return at
}

// WriteAttrs is WriteAt and sets attributes with the last of it.
func (c *Client) WriteAttrs(ctx context.Context, ino uint64, spans []Span, mtime int64, attrs *meta.Attrs) (*meta.Inode, error) {
	if err := c.settle(ctx, ino); err != nil {
		return nil, err
	}
	now, err := c.Inode(ctx, ino)
	if err != nil {
		return nil, err
	}
	cs, err := c.FileChunk(ctx, now)
	if err != nil {
		return nil, err
	}
	byPiece := split(spans, int64(cs))
	idxs := make([]uint64, 0, len(byPiece))
	for i := range byPiece {
		idxs = append(idxs, i)
	}
	slices.Sort(idxs)
	if len(idxs) == 0 {
		if attrs != nil {
			return c.SetAttr(ctx, &meta.SetAttr{Ino: ino, Attrs: *attrs, Shown: shownAt(ctx)})
		}
		return c.Inode(ctx, ino)
	}
	// Several changes are made in their order, but the content of the next is
	// uploaded while the one before is still going on.
	type run struct {
		done chan struct{}
		i    *meta.Inode
		err  error
	}
	var runs []*run
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	all := parts(idxs, byPiece)
	for n, part := range all {
		if n >= partsAtOnce {
			before := runs[n-partsAtOnce]
			if <-before.done; before.err != nil {
				break
			}
		}
		r, turn := &run{done: make(chan struct{})}, func() error { return nil }
		if n > 0 {
			prev := runs[n-1]
			turn = func() error {
				if <-prev.done; prev.err != nil {
					return errBefore
				}
				return nil
			}
		}
		runs = append(runs, r)
		do := func() {
			defer close(r.done)
			a, ctx := attrs, ctx
			if part[len(part)-1] != idxs[len(idxs)-1] {
				a = nil
				if by := byOf(ctx); by != nil {
					ctx = ByJournal(ctx, &meta.ByJournal{ID: by.ID, Taker: by.Taker, After: by.After}) // not all is there yet
				}
			}
			for try := 0; ; try++ {
				r.i, r.err = c.writePieces(ctx, now, cs, part, byPiece, mtime, a, try > 0, turn)
				if (meta.CodeOf(r.err) == meta.Changed || errors.Is(r.err, errRemembered)) && try < 200 {
					if try >= 3 { // many at once: not all of them again at the same moment
						select {
						case <-time.After(mrand.N(min(time.Millisecond<<(try-3), 50*time.Millisecond))):
						case <-ctx.Done():
							return
						}
					}
					continue // another changed a piece first: make ours on top of it
				}
				return
			}
		}
		if len(all) == 1 {
			do()
		} else {
			go do()
		}
	}
	var last *meta.Inode
	for _, r := range runs {
		if <-r.done; r.err != nil && err == nil {
			err = r.err
			cancel() // those after it can't be made
		}
		last = r.i
	}
	if err != nil {
		return nil, err
	}
	return last, nil
}

// partsAtOnce is how many changes of one large write are prepared at once. Each
// holds up to 64 chunks in memory once more.
const partsAtOnce = 2

// errBefore is for a change that isn't made as the one before it failed.
var errBefore = errors.New("an earlier part of this couldn't be written")

// parts cuts pieces in what one change can have: 64 of them, and no more than
// meta.MaxPieces with each small write counted, as each can become a layer.
func parts(idxs []uint64, spans map[uint64][]Span) (l [][]uint64) {
	from, n := 0, 0
	for at, idx := range idxs {
		k := 1
		if len(spans[idx]) <= foldLayers { // see few
			k = len(spans[idx])
		}
		if at-from == 64 || n+k > meta.MaxPieces {
			l = append(l, idxs[from:at])
			from, n = at, 0
		}
		n += k
	}
	return append(l, idxs[from:])
}

// writePieces makes one change of up to 64 pieces. now is the file as it was a
// moment ago: only its bucket has to be right. The change waits for turn, which
// says whether it may be made.
func (c *Client) writePieces(ctx context.Context, now *meta.Inode, cs int, idxs []uint64, spans map[uint64][]Span, mtime int64, attrs *meta.Attrs, again bool, turn func() error) (*meta.Inode, error) {
	ino := now.Ino
	var whole []uint64
	var l layers
	for _, idx := range idxs {
		if few(spans[idx], int64(now.Size)-int64(idx)*int64(cs), int64(cs)) {
			l.add(idx, spans[idx])
		} else {
			whole = append(whole, idx)
		}
	}
	if again {
		for _, idx := range l.idxs { // it may have more than it can have
			if err := c.fold(ctx, ino, idx, foldLayers); err != nil {
				return nil, err
			}
		}
	}
	blocks := make([]block, len(whole))
	swaps := make([]meta.Swap, len(whole))
	r, remembered := &meta.PiecesReply{}, false
	if len(whole) > 0 {
		var err error
		if r, remembered, err = c.pieces(ctx, ino, whole[0], int(min(whole[len(whole)-1]-whole[0]+1, meta.MaxPieces)), again); err != nil {
			return nil, err
		}
	}
	have := map[uint64]meta.Place{}
	for _, p := range r.Places {
		have[p.Piece.Idx] = p
	}
	errs := make(chan error, len(whole))
	sem := make(chan struct{}, 8)
	for n, idx := range whole {
		go func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			old, ok := have[idx]
			servers := r.Servers
			if !ok && !remembered && idx-whole[0] >= meta.MaxPieces { // far apart: not in the first answer
				r2, _, err := c.pieces(ctx, ino, idx, 1, again)
				if err != nil {
					errs <- err
					return
				}
				for _, p := range r2.Places {
					if p.Piece.Idx == idx {
						old, ok, servers = p, true, r2.Servers
					}
				}
			}
			end := int64(old.Piece.End())
			for _, s := range spans[idx] {
				end = max(end, s.Off+int64(len(s.Data)))
			}
			data := uncopied(spans[idx], end)
			if data == nil {
				data = make([]byte, end)
				if ok && !Covers(spans[idx], int64(old.Piece.End())) {
					if err := c.part(ctx, old, servers, data, 0); err != nil {
						if remembered {
							err = errRemembered
						}
						errs <- err
						return
					}
				}
				for _, s := range spans[idx] {
					copy(data[s.Off:], s.Data)
				}
			}
			blocks[n] = block{idx, chunkstore.Sum(data), data}
			swaps[n] = meta.Swap{Idx: idx, Old: old.Piece.ID(), New: blocks[n].hash, Size: uint32(len(data))}
			errs <- nil
		}()
	}
	var err error
	for range whole {
		if e := <-errs; e != nil {
			err = e
		}
	}
	if err != nil {
		return nil, err
	}
	adds := l.done()
	var done meta.Patched
	err = c.commit(ctx, now.Bucket, append(slices.Clone(blocks), l.blocks...), func(s *stored) error {
		if err := turn(); err != nil {
			return err
		}
		before := c.mem.places(ino)
		done = meta.Patched{}
		i := &done.Inode
		var ch *change
		known := func() {
			for n := range adds {
				adds[n].Seq = i.Data
			}
			ch = &change{i: i, was: done.Was, blocks: blocks, adds: adds, s: s}
			// Before the file itself: who reads it meanwhile finds places that are as
			// new as the file or newer, and doesn't have to ask for them.
			c.large.changed(ch)
		}
		t, at, err := c.do(ctx, "patch", &meta.Patch{Ino: ino, Swaps: swaps, Adds: adds, Receipts: s.receipts, Ticket: s.ticket, Mtime: mtime, Attrs: attrs, By: byOf(ctx), Shown: shownAt(ctx)}, &done, &extra{rely: s.rely, done: known})
		if err != nil {
			return err
		}
		c.mem.got(t, at, func() {
			if before != nil && before.Inode.Data == done.Was {
				c.mem.putPlaces(ch.on(before), at)
			} else {
				c.mem.putInode(i, at)
			}
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.folds.note(ino, cs, done.Layers)
	return &done.Inode, nil
}

// change is what a write did to a file.
type change struct {
	i      *meta.Inode // after it
	was    uint64      // Data before it
	blocks []block     // whole pieces
	adds   []meta.Add
	holes  []uint64 // pieces that have nothing any more, in order
	s      *stored
}

// rewritten is where a file's content is after all of it was stored.
func rewritten(r *meta.PiecesReply, i *meta.Inode, blocks []block, s *stored) *meta.PiecesReply {
	return (&change{i: i, blocks: blocks, s: s}).on(r)
}

// on is where the content that r tells of is after the change. Copies that were
// there before and not uploaded now aren't known. r stays as it is.
func (ch *change) on(r *meta.PiecesReply) *meta.PiecesReply {
	out := *r
	out.Inode, out.Places = ch.i, slices.Clone(r.Places)
	out.Servers = withServers(r.Servers, ch.s.servers)
	if len(ch.holes) > 0 {
		out.Places = without(out.Places, ch.holes)
	}
	at := func(idx uint64) *meta.Place {
		n, ok := slices.BinarySearchFunc(out.Places, idx, func(p meta.Place, idx uint64) int { return cmp.Compare(p.Piece.Idx, idx) })
		if !ok {
			out.Places = slices.Insert(out.Places, n, meta.Place{Piece: meta.Piece{Idx: idx}})
		}
		return &out.Places[n]
	}
	copies := func(h meta.Hash) []meta.Copy { return copiesOf(ch.s.receipts, h) }
	for _, b := range ch.blocks {
		if len(b.data) > 0 {
			*at(b.idx) = meta.Place{Piece: meta.Piece{Idx: b.idx, Hash: b.hash, Size: uint32(len(b.data))}, Copies: copies(b.hash)}
		}
	}
	adds, order := map[uint64][]meta.Layer{}, []uint64{}
	for _, a := range ch.adds {
		if adds[a.Idx] == nil {
			order = append(order, a.Idx)
		}
		adds[a.Idx] = append(adds[a.Idx], a.Layer)
	}
	of := map[meta.Hash][]meta.Copy{} // many layers are in one chunk
	for _, idx := range order {
		at(idx).Add(adds[idx], func(h meta.Hash) []meta.Copy {
			c, ok := of[h]
			if !ok {
				c = copies(h)
				of[h] = c
			}
			return c
		})
	}
	return &out
}

// errRemembered means that a copy wasn't where it was remembered to be.
var errRemembered = errors.New("a chunk isn't where it was")

// split says what of spans goes to which piece, with offsets in that, in the order
// given.
func split(spans []Span, cs int64) map[uint64][]Span {
	of := map[uint64][]Span{}
	for _, s := range spans {
		for off, data := s.Off, s.Data; len(data) > 0; {
			idx, in := uint64(off/cs), off%cs
			n := min(int64(len(data)), cs-in)
			of[idx] = append(of[idx], Span{in, data[:n], cap(s.Data)})
			off, data = off+n, data[n:]
		}
	}
	return of
}

// uncopied returns the one span that is all of a piece of size bytes, which then needs
// no copy, or nil. A small part of a large buffer is copied all the same, as the
// caches would keep all of that. The part itself doesn't tell: the last one ends
// where the buffer does.
func uncopied(spans []Span, size int64) []byte {
	if len(spans) != 1 || spans[0].Off != 0 || int64(len(spans[0].Data)) != size || int64(spans[0].room) > 2*size {
		return nil
	}
	return spans[0].Data
}

// Covers says whether spans leave nothing of the first size bytes.
func Covers(spans []Span, size int64) bool {
	byOff := func(a, b Span) int { return cmp.Compare(a.Off, b.Off) }
	if !slices.IsSortedFunc(spans, byOff) {
		spans = slices.SortedFunc(slices.Values(spans), byOff) // theirs is in the order of writing
	}
	at := int64(0)
	for _, x := range spans {
		if x.Off > at {
			break
		}
		at = max(at, x.Off+int64(len(x.Data)))
	}
	return at >= size
}

// Truncate makes a file shorter or longer.
func (c *Client) Truncate(ctx context.Context, ino uint64, size int64, mtime int64) (*meta.Inode, error) {
	if err := c.settle(ctx, ino); err != nil {
		return nil, err
	}
	cs, err := c.cut(ctx, ino)
	if err != nil {
		return nil, err
	}
	for try := 0; ; try++ {
		req := &meta.Truncate{Ino: ino, Size: uint64(size), Mtime: mtime}
		var blocks []block
		r, _, err := c.pieces(ctx, ino, uint64(size)/uint64(cs), 1, true)
		if err != nil {
			return nil, err
		}
		if in := size % int64(cs); in > 0 && len(r.Places) > 0 && r.Places[0].Piece.Idx == uint64(size)/uint64(cs) && int64(r.Places[0].Piece.End()) > in {
			b := make([]byte, in)
			if err := c.part(ctx, r.Places[0], r.Servers, b, 0); meta.CodeOf(err) == meta.Changed && try < 200 {
				continue
			} else if err != nil {
				return nil, err
			}
			blocks = []block{{uint64(size) / uint64(cs), chunkstore.Sum(b), b}}
			req.Last = &meta.Swap{Idx: blocks[0].idx, Old: r.Places[0].Piece.ID(), New: blocks[0].hash, Size: uint32(in)}
		}
		var t *meta.Truncated
		err = c.commit(ctx, r.Inode.Bucket, blocks, func(s *stored) (err error) {
			req.Receipts, req.Ticket = s.receipts, s.ticket
			t = &meta.Truncated{}
			_, _, err = c.do(ctx, "truncate", req, t, &extra{rely: s.rely})
			return err
		})
		if meta.CodeOf(err) == meta.Changed && try < 200 || err == nil && t.More {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &t.Inode, nil
	}
}

// Built is content that is stored but has no name yet.
type Built struct {
	Ino    uint64 // of a file being built, 0 when the pieces are here instead
	Pieces []meta.Piece
	Size   int64
	MD5    [md5.Size]byte
	blocks []block
	bucket uint32
	free   func() // gives back the memory of blocks, if set
}

func (b *Built) ETag() string { return hex.EncodeToString(b.MD5[:]) }

// batch is how many chunks are stored and recorded together.
const batch = 16

// firstRead is how much of a file is read at first, and then four times as much
// each time, as long as it may be a small one.
const firstRead = 4 << 10

// UploadBytes is the memory that all uploads share. Beside it each has a chunk or two.
const UploadBytes = 128 << 20

// budget is memory that several share.
type budget struct{ left atomic.Int64 }

func (r *budget) take(n int64) bool {
	if r.left.Add(-n) >= 0 {
		return true
	}
	r.left.Add(n)
	return false
}

func (r *budget) give(n int64) { r.left.Add(n) }

type sized struct {
	io.Reader
	n int64
}

// Sized tells Build how much there most likely is to read, so that it takes no
// more memory than that needs. If n is negative or wrong nothing else is.
func Sized(r io.Reader, n int64) io.Reader { return sized{r, n} }

// expected is how much there is to read, or less than 0.
func expected(r io.Reader) int64 {
	switch r := r.(type) {
	case sized:
		return r.n
	case interface{ Len() int }: // bytes.Reader and the like
		return int64(r.Len())
	}
	return -1
}

// Build stores all of r for a bucket. A small file is only held until it is
// named, unless asFile asks for one being built all the same. Use Discard for
// one that isn't wanted after all.
func (c *Client) Build(ctx context.Context, b *meta.Bucket, r io.Reader, asFile bool) (_ *Built, err error) {
	cs, err := c.bucketChunk(ctx, b)
	if err != nil {
		return nil, err
	}
	out := &Built{bucket: b.ID}
	sum := md5.New()
	var idx uint64
	size := expected(r)
	var probe [512]byte           // to see whether there is more, before memory is taken for it
	sem := make(chan struct{}, 2) // batches on their way
	arrived := func() {           // waits for all of those
		for range cap(sem) {
			sem <- struct{}{}
		}
		for range cap(sem) {
			<-sem
		}
	}
	// Each batch has more than a chunk only while all uploads together don't take
	// too much memory. When they do, an upload has one batch at a time. So with many
	// at once each goes on in smaller steps, and none has to wait for another.
	next := func() (blocks []block, end bool, held int64, err error) {
		defer func() {
			if err != nil {
				c.upMem.give(held)
				held = 0
			}
		}()
		for len(blocks) < batch {
			ok := false
			if idx > 0 { // the first isn't counted, as most files are small
				ok = c.upMem.take(int64(cs))
				if !ok && len(blocks) > 0 {
					return blocks, false, held, nil
				}
				if !ok {
					arrived()
					ok = c.upMem.take(int64(cs))
				}
				if ok {
					held += int64(cs)
				}
			}
			var data []byte
			if left := size - out.Size; left > 0 {
				data = make([]byte, min(int64(cs), left))
			} else if idx == 0 {
				data = make([]byte, min(cs, firstRead))
			}
			// Not io.ReadFull, whose error for a short last piece looks like
			// that of a body that was cut off.
			n, err := 0, error(nil)
			for n < cs && err == nil {
				var m int
				if n < len(data) {
					m, err = r.Read(data[n:])
					n += m
					continue
				}
				if m, err = r.Read(probe[:min(len(probe), cs-n)]); m > 0 {
					most := cs
					if idx == 0 {
						most = min(cs, max(4*n, firstRead))
					}
					more := make([]byte, max(most, n+m))
					copy(more, data)
					copy(more[n:], probe[:m])
					data, n = more, n+m
				}
			}
			if n > 0 {
				data = data[:n]
				sum.Write(data)
				blocks = append(blocks, block{idx, chunkstore.Sum(data), data})
				idx++
				out.Size += int64(n)
			} else if ok { // it was for nothing, and there may be no block to go with it
				c.upMem.give(int64(cs))
				held -= int64(cs)
			}
			if err == io.EOF {
				return blocks, true, held, nil
			}
			if err != nil {
				return nil, false, held, err
			}
		}
		return blocks, false, held, nil
	}
	blocks, end, held, err := next()
	if err != nil {
		return nil, err
	}
	if end && !asFile {
		out.blocks = blocks
		for _, b := range blocks {
			out.Pieces = append(out.Pieces, meta.Piece{Idx: b.idx, Hash: b.hash, Size: uint32(len(b.data))})
		}
		sum.Sum(out.MD5[:0])
		if held > 0 {
			// Put and Discard do it, and this if somebody forgets to call either.
			out.free = sync.OnceFunc(func() { c.upMem.give(held) })
			runtime.AddCleanup(out, func(free func()) { free() }, out.free)
		}
		return out, nil
	}
	i, err := do[meta.Inode](c, ctx, "build", &meta.Build{Bucket: b.Name})
	if err != nil {
		c.upMem.give(held)
		return nil, err
	}
	out.Ino = i.Ino
	defer func() {
		if err != nil {
			c.Discard(out)
		}
	}()
	// Two batches are on their way while a third is read.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		if len(blocks) > 0 {
			sem <- struct{}{}
			wg.Add(1)
			go func(blocks []block, held int64) {
				defer wg.Done()
				defer func() { <-sem }()
				defer c.upMem.give(held)
				err := c.commit(ctx, b.ID, blocks, func(s *stored) error {
					p := &meta.Patch{Ino: out.Ino, Receipts: s.receipts, Ticket: s.ticket}
					for _, b := range blocks {
						p.Swaps = append(p.Swaps, meta.Swap{Idx: b.idx, New: b.hash, Size: uint32(len(b.data))})
					}
					_, _, err := c.do(ctx, "patch", p, nil, &extra{rely: s.rely})
					return err
				})
				if err != nil {
					select {
					case errs <- err:
					default:
					}
					cancel()
				}
			}(blocks, held)
		}
		if end {
			break
		}
		if blocks, end, held, err = next(); err != nil {
			return nil, err
		}
		select {
		case err := <-errs:
			c.upMem.give(held)
			return nil, err
		default:
		}
	}
	wg.Wait()
	select {
	case err := <-errs:
		return nil, err
	default:
	}
	sum.Sum(out.MD5[:0])
	return out, nil
}

// Discard drops what Build made.
func (c *Client) Discard(b *Built) {
	if b != nil && b.free != nil {
		b.free()
	}
	if b != nil && b.Ino != 0 {
		ctx, cancel := context.WithTimeout(c.ctx, c.cfg.Patience)
		defer cancel()
		c.Do(ctx, "discard", &meta.Discard{Ino: b.Ino}, nil)
	}
}

// Put gives a path what Build made. Set in r all but the content: Bucket, Path,
// ETag, Attrs, UID, GID and the conditions.
func (c *Client) Put(ctx context.Context, r *meta.PutObject, b *Built) (*meta.Inode, error) {
	if b.free != nil {
		defer b.free()
	}
	r.Ino, r.Pieces, r.Size = b.Ino, b.Pieces, uint64(b.Size)
	var i *meta.Inode
	err := c.commit(ctx, b.bucket, b.blocks, func(s *stored) (err error) {
		r.Receipts, r.Ticket = s.receipts, s.ticket
		i = &meta.Inode{}
		_, _, err = c.do(ctx, "put-object", r, i, &extra{rely: s.rely})
		return err
	})
	return i, err
}

// Join makes one file being built of several, in order. Where all but the last
// are whole numbers of chunks nothing is read or stored again.
func (c *Client) Join(ctx context.Context, b *meta.Bucket, inos []uint64) (*Built, error) {
	cs, err := c.bucketChunk(ctx, b)
	if err != nil {
		return nil, err
	}
	var files []*meta.Inode
	aligned := true
	for n, ino := range inos {
		i, err := c.Inode(ctx, ino)
		if err != nil {
			return nil, err
		}
		files = append(files, i)
		aligned = aligned && (n == len(inos)-1 || i.Size%uint64(cs) == 0)
	}
	if aligned {
		out, err := c.share(ctx, b, files, uint64(cs))
		if meta.CodeOf(err) != meta.NeedChunks {
			return out, err
		}
		// This bucket wants more copies than there are: store them.
	}
	var rs []io.Reader
	for _, i := range files {
		r := c.Reader(ctx, i, 0, int64(i.Size))
		defer r.Close()
		rs = append(rs, r)
	}
	size := int64(0)
	for _, i := range files {
		size += int64(i.Size)
	}
	return c.Build(ctx, b, Sized(io.MultiReader(rs...), size), true)
}

func (c *Client) share(ctx context.Context, b *meta.Bucket, files []*meta.Inode, cs uint64) (*Built, error) {
	i, err := do[meta.Inode](c, ctx, "build", &meta.Build{Bucket: b.Name})
	if err != nil {
		return nil, err
	}
	out := &Built{Ino: i.Ino, bucket: b.ID}
	at := uint64(0)
	for _, f := range files {
		n := (f.Size + cs - 1) / cs
		for done := uint64(0); done < n; done += meta.MaxPieces {
			if err := c.Do(ctx, "copy-pieces", &meta.CopyPieces{From: f.Ino, FromVersion: f.Version, FromIdx: done,
				To: i.Ino, ToIdx: at + done, Count: min(n-done, meta.MaxPieces)}, nil); err != nil {
				c.Discard(out)
				return nil, err
			}
		}
		at += n
		out.Size += int64(f.Size)
	}
	return out, nil
}
