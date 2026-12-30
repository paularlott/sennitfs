package client

import (
	"context"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/timing"
)

// Reads here and there, as databases make them, get only the blocks of 4 KiB they
// want and not whole chunks. Memory keeps those one by one, beside whole chunks.

const (
	partFrom  = 16 << 10  // chunks up to this are always got whole
	wholeFrom = 256 << 10 // after so many bytes read in order, or a chunk, whole ones are got
	diskAfter = 8         // so many parts of a chunk have it put into the disk cache
	aroundOne = 4         // blocks: those around one that is wanted come with it, while memory has room
	// The same for a chunk on this machine: so much is unpacked anyway.
	aroundHere = 16
)

// part puts a piece's content from off on into p, which is all zeros.
func (c *Client) part(ctx context.Context, pl meta.Place, servers map[string]string, p []byte, off int) error {
	return c.partOf(ctx, pl, servers, p, off, false)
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
	roomy, around := c.cache.roomy(), func(n int) (int, int) {
		return lo - lo%n, min((hi+n-1)/n*n, (size+bs-1)/bs)
	}
	from, to = lo, hi
	if roomy {
		from, to = around(aroundHere)
	}
	p := c.direct(ctx, h, at, servers, from*bs, (to-from)*bs)
	if p != nil {
		lo, hi = from, to
	} else if roomy {
		lo, hi = around(aroundOne)
	}
	off, here := lo*bs, p != nil
	get := func(a meta.Address) (err error) {
		what := "chunk part get, network"
		if c.here.is(a.Addr) {
			what = "chunk part get, here"
		}
		defer timing.Of(what).Since(time.Now())
		p, err = c.cfg.Cluster.GetPart(ctx, a, h, off, (hi-lo)*bs)
		if err == nil && (p.Off != off || !p.Good(h) || len(p.Data) == p.Size && chunkstore.Sum(p.Data) != h) {
			err = chunkstore.ErrCorrupt
		}
		return err
	}
	if !here {
		if err := c.from(ctx, h, at, servers, get); err != nil {
			return nil, 0, err
		}
		if c.disk != nil {
			c.often(h, at, servers)
		}
	}
	keep := !here || roomy     // the kernel has those from here
	if len(p.Data) == p.Size { // it is a small one
		if keep {
			c.keep(h, p.Data)
		}
		return p.Data, 0, nil
	}
	for n := 0; keep && n*bs < len(p.Data); n++ {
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

// direct reads blocks of a chunk that is on this machine without asking for each.
// It returns nil if that can't be done.
func (c *Client) direct(ctx context.Context, h meta.Hash, at []meta.Copy, servers map[string]string, off, n int) *chunkstore.Part {
	for _, cp := range at {
		if addr := servers[cp.Server]; c.here.is(addr) {
			if p := c.near.part(ctx, meta.Address{ID: cp.Server, Addr: addr}, h, off, n); p != nil {
				return p
			}
		}
	}
	return nil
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

// from has get read a chunk, from one copy after another until one is good. Those
// on this machine come first, as they take nothing of the network.
func (c *Client) from(ctx context.Context, h meta.Hash, at []meta.Copy, servers map[string]string, get func(meta.Address) error) error {
	copies := slices.Clone(at)
	rand.Shuffle(len(copies), func(i, j int) { copies[i], copies[j] = copies[j], copies[i] })
	for i, cp := range copies {
		if c.here.is(servers[cp.Server]) {
			copies[0], copies[i] = copies[i], copies[0]
			break
		}
	}
	return c.try(ctx, h, copies, servers, get)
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
