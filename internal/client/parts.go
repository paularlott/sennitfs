package client

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/timing"
)

// Reads here and there, as databases make them, get only the blocks of 4 KiB they
// want and not whole chunks. Memory keeps those one by one, beside whole chunks.

const (
	partFrom  = 16 << 10  // chunks up to this are always got whole
	wholeFrom = 256 << 10 // after so many bytes read in order, or a chunk, whole ones are got
	diskAfter = 8         // so many parts of a chunk have it put into the disk cache
	aroundOne = 4         // blocks: those around one that is wanted come with it, while memory has room
)

// part puts a piece's content from off on into p, which is all zeros.
func (c *Client) part(ctx context.Context, pl meta.Place, servers map[string]string, p []byte, off int) error {
	return c.partOf(ctx, &pl, servers, p, off, false)
}

// some returns the content of a chunk between two places at least, and where in
// the chunk that begins. size is that of the chunk, or the most it can have. With
// few, others near it aren't expected to be read next.
func (c *Client) some(ctx context.Context, h meta.Hash, at []meta.Copy, servers map[string]string, from, to, size int, few bool) ([]byte, int, error) {
	first, end := chunkstore.Blocks(from, to-from, size)
	if !few || size <= partFrom || 2*(end-first) > size || c.cache.soon(h) || c.disk != nil && c.disk.has(h) {
		b, err := c.chunk(ctx, h, at, servers)
		return b, 0, err
	}
	const bs = chunkstore.BlockSize
	blocks := make([][]byte, (end-first+bs-1)/bs)
	miss, last := -1, 0
	for n := range blocks {
		if blocks[n] = c.cache.block(h, first/bs+n); blocks[n] == nil {
			if last = n; miss < 0 {
				miss = n
			}
		}
	}
	if miss < 0 {
		return join(blocks), first, nil
	}
	// Four blocks take hardly longer than one. While memory is far from full they
	// cost nothing there either, and others that are read soon are often near.
	lo, hi := first/bs+miss, first/bs+last+1
	if c.cache.roomy() {
		lo, hi = lo-lo%aroundOne, min((hi+aroundOne-1)/aroundOne*aroundOne, (size+bs-1)/bs)
	}
	off := lo * bs
	p, err := fromCopy(ctx, c, h, at, servers, func(ctx context.Context, a meta.Address) (*chunkstore.Part, error) {
		what := "chunk part get, network"
		if c.here.is(a.Addr) {
			what = "chunk part get, here"
		}
		defer timing.Of(what).Since(time.Now())
		p, err := c.cfg.Cluster.GetPart(ctx, a, h, off, (hi-lo)*bs) // which checks the blocks
		if err == nil && (p.Off != off || len(p.Data) == p.Size && chunkstore.Sum(p.Data) != h) {
			err = chunkstore.ErrCorrupt
		}
		return p, err
	})
	if err != nil {
		return nil, 0, err
	}
	if c.disk != nil {
		c.often(h, at, servers)
	}
	if len(p.Data) == p.Size { // it is a small one
		c.keep(h, p.Data)
		return p.Data, 0, nil
	}
	for n := 0; n*bs < len(p.Data); n++ {
		b := p.Data[n*bs : min((n+1)*bs, len(p.Data))]
		if len(p.Data) > bs {
			b = slices.Clone(b) // or one block would hold on to all of them
		}
		c.cache.putBlock(h, off/bs+n, b)
	}
	if miss == 0 && last == len(blocks)-1 {
		return p.Data, off, nil
	}
	got := p.Data[min(first+miss*bs-off, len(p.Data)):min(first+(last+1)*bs-off, len(p.Data))]
	return join(append(append(blocks[:miss:miss], got), blocks[last+1:]...)), first, nil
}

func join(l [][]byte) []byte {
	if len(l) == 1 {
		return l[0]
	}
	return slices.Concat(l...)
}

// often has a chunk that parts are read of again and again put into the disk
// cache, which has only whole ones.
func (c *Client) often(h meta.Hash, at []meta.Copy, servers map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.parts == nil || len(c.parts) >= 100_000 {
		c.parts = map[meta.Hash]uint8{}
	}
	if c.parts[h]++; c.parts[h] < diskAfter {
		return
	}
	select {
	case c.large.slots <- struct{}{}:
	default:
		return // at the next one
	}
	delete(c.parts, h)
	go func() {
		defer func() { <-c.large.slots }()
		ctx, cancel := c.patience(c.ctx)
		defer cancel()
		c.chunk(ctx, h, at, servers)
	}()
}

const (
	slowAfter = 3 * time.Second  // without an answer another copy is asked as well
	slowFor   = 30 * time.Second // and so long that server is asked last
)

// slow are servers that didn't answer in time, and when.
type slow struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func (s *slow) is(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.m[id]
	if ok && time.Since(at) > slowFor {
		delete(s.m, id)
		ok = false
	}
	return ok
}

func (s *slow) note(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]time.Time{}
	}
	s.m[id] = time.Now()
}

// order is in which the copies of a chunk are asked for. Those on this machine
// come first, as they take nothing of the network, and those on servers that were
// slow a moment ago last.
func (c *Client) order(at []meta.Copy, servers map[string]string) []meta.Copy {
	copies := slices.DeleteFunc(slices.Clone(at), func(cp meta.Copy) bool { return servers[cp.Server] == "" })
	if len(copies) < 2 {
		return copies
	}
	rand.Shuffle(len(copies), func(i, j int) { copies[i], copies[j] = copies[j], copies[i] })
	rank := func(cp meta.Copy) int {
		switch {
		case c.slow.is(cp.Server):
			return 2
		case c.here.is(servers[cp.Server]):
			return 0
		}
		return 1
	}
	slices.SortStableFunc(copies, func(a, b meta.Copy) int { return rank(a) - rank(b) })
	return copies
}

// fromCopy has get read a chunk, from one copy after another until one is good. When
// one takes long the next is asked as well, and the first answer counts: a disk
// that hangs is no reason to wait for it.
//
// The first is read right here, as another goroutine takes longer to wake up than
// anything else here.
func fromCopy[T any](ctx context.Context, c *Client, h meta.Hash, at []meta.Copy, servers map[string]string, get func(context.Context, meta.Address) (T, error)) (T, error) {
	var none T
	copies := c.order(at, servers)
	if len(copies) == 0 {
		return none, unreadable(h, len(at), nil)
	}
	try := func(ctx context.Context, cp meta.Copy) (T, error) {
		got, err := get(ctx, meta.Address{ID: cp.Server, Addr: servers[cp.Server]})
		if err != nil && ctx.Err() == nil {
			c.cfg.Cluster.ReportBad(h, cp)
			err = fmt.Errorf("%s: %w", cp.Server, err)
		}
		return got, err
	}
	first, more := copies[0], copies[1:]
	own, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		got T
		err error
	}
	others := make(chan answer, 1)
	var t *time.Timer
	if len(more) > 0 { // or there is nobody else to ask, however long it takes
		t = time.AfterFunc(slowAfter, func() {
			c.slow.note(first.Server)
			got, err := fromAny(own, c, more, try)
			others <- answer{got, err}
			if err == nil {
				cancel()
			}
		})
	}
	got, err := try(own, first)
	late := t != nil && !t.Stop()
	if err == nil {
		return got, nil
	}
	var a answer
	switch {
	case late:
		a = <-others
	case ctx.Err() != nil:
	case len(more) > 0:
		a.got, a.err = fromAny(own, c, more, try)
	default:
		a.err = errNoOther
	}
	if ctx.Err() != nil {
		return none, ctx.Err()
	}
	if a.err != nil {
		return none, unreadable(h, len(at), errors.Join(err, a.err))
	}
	return a.got, nil
}

var errNoOther = errors.New("there is no other copy")

// fromAny is fromCopy for when it no longer matters how long it takes to ask.
func fromAny[T any](ctx context.Context, c *Client, copies []meta.Copy, try func(context.Context, meta.Copy) (T, error)) (T, error) {
	type answer struct {
		n   int
		got T
		err error
	}
	answers := make(chan answer, len(copies))
	next, waiting := 0, 0
	ask := func() {
		if next < len(copies) {
			n := next
			next, waiting = next+1, waiting+1
			go func() {
				got, err := try(ctx, copies[n])
				answers <- answer{n, got, err}
			}()
		}
	}
	var errs []error
	var none T
	answered := make([]bool, len(copies))
	t := time.NewTimer(slowAfter)
	defer t.Stop()
	for ask(); waiting > 0; {
		select {
		case a := <-answers:
			if a.err == nil {
				return a.got, nil
			}
			if ctx.Err() != nil {
				return none, ctx.Err()
			}
			waiting--
			answered[a.n] = true
			errs = append(errs, a.err)
			if waiting == 0 {
				ask()
				t.Reset(slowAfter)
			}
		case <-t.C:
			if next < len(copies) { // the last one isn't slower than any other
				for n := range next {
					if !answered[n] {
						c.slow.note(copies[n].Server)
					}
				}
				ask()
				t.Reset(slowAfter)
			}
		case <-ctx.Done():
			return none, ctx.Err()
		}
	}
	return none, errors.Join(errs...)
}

func unreadable(h meta.Hash, copies int, err error) error {
	if copies == 0 { // not one on a server that is down either, so waiting is in vain
		return &meta.Error{Code: meta.Lost, Text: fmt.Sprintf("chunk %s is lost: there is no copy of it on any disk", h)}
	}
	return &meta.Error{Code: meta.Unavailable, Text: fmt.Sprintf("chunk %s can't be read from any of %d copies: %v", h, copies, err)}
}

// here knows which addresses are this machine's.
type here struct {
	mu    sync.Mutex
	ips   map[netip.Addr]bool
	hosts map[string]bool // by the address of a server as it is written
	at    time.Time
}

const hereFor = time.Minute // then the addresses are looked at again

func (x *here) is(addr string) bool {
	if addr == "" {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.ips == nil || time.Since(x.at) > hereFor {
		x.ips, x.hosts, x.at = map[netip.Addr]bool{}, map[string]bool{}, time.Now()
		l, _ := net.InterfaceAddrs() // without them none is here
		for _, a := range l {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				x.ips[p.Addr().Unmap()] = true
			}
		}
	}
	is, ok := x.hosts[addr]
	if ok {
		return is
	}
	host, _, _ := net.SplitHostPort(addr)
	if ip, err := netip.ParseAddr(host); err == nil {
		is = x.ips[ip.Unmap().WithZone("")]
	} else {
		go x.resolve(addr, host) // nobody waits for a name server
	}
	x.hosts[addr] = is
	return is
}

func (x *here) resolve(addr, host string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.hosts[addr] = slices.ContainsFunc(l, func(ip netip.Addr) bool { return x.ips[ip.Unmap()] })
}
