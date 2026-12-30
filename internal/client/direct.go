package client

import (
	"container/list"
	"context"
	"os"
	"sync"
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/timing"
)

// Blocks of chunks on this machine are read from the chunk server's files, which it
// gives us open: see wire/direct.go. They needn't be kept in memory here, as the
// kernel does that. So there is more room for those from other machines.

// nearby is what a Cluster can do besides if chunk servers may be on this machine.
type nearby interface {
	Direct(ctx context.Context, from meta.Address, h meta.Hash) (*chunkstore.Located, error)
	OpenPack(ctx context.Context, d *chunkstore.Located) (*os.File, error)
	Used(ctx context.Context, to meta.Address, u *chunkstore.Used) error
}

const (
	directBytes = 32 << 20         // for how chunks are stored: some 20 GB in chunks of 1 MiB
	directIdle  = 30 * time.Second // then a file is closed
	directTell  = time.Second      // the server is told what was read
	directNot   = 5 * time.Second  // for so long one that didn't say where a chunk is isn't asked again
	directNever = time.Minute      // and one that doesn't give us its files
	directAgain = 10 * time.Second // reads of a chunk this close together are told of as one
)

type direct struct {
	c *Client
	n nearby // nil if there is nobody

	mu      sync.Mutex
	size    int64
	lru     *list.List // of *directChunk
	m       map[directKey]*list.Element
	files   map[packOf]*packFile
	not     map[string]time.Time // servers, until when
	used    map[meta.Address]*chunkstore.Used
	running bool
	closed  bool
}

type directKey struct {
	server string
	h      meta.Hash
}

type packOf struct {
	server, disk string
	pack         uint32
}

type packFile struct {
	f    *os.File
	used time.Time
}

type directChunk struct {
	k    directKey
	d    *chunkstore.Direct
	told time.Time
}

func newDirect(c *Client) *direct {
	n, _ := c.cfg.Cluster.(nearby)
	return &direct{c: c, n: n, lru: list.New(), m: map[directKey]*list.Element{}, files: map[packOf]*packFile{},
		not: map[string]time.Time{}, used: map[meta.Address]*chunkstore.Used{}}
}

// part reads blocks of a chunk on this machine. It returns nil if that can't be
// done: then the server is to be asked, which also finds out what is wrong.
func (x *direct) part(ctx context.Context, a meta.Address, h meta.Hash, off, n int) *chunkstore.Part {
	if x.n == nil {
		return nil
	}
	k := directKey{a.ID, h}
	for range 2 { // the second time with what the server says now
		d, f, old := x.known(k)
		if d == nil {
			if d, f = x.ask(ctx, a, k); d == nil {
				return nil
			}
		}
		began := time.Now()
		if p := d.Part(h, f, off, n); p != nil {
			timing.Of("chunk part get, direct").Since(began)
			x.note(a, k, len(p.Data))
			return p
		}
		x.forget(k)
		if !old {
			return nil
		}
	}
	return nil
}

// known returns how a chunk is stored and the file, if both are here.
func (x *direct) known(k directKey) (*chunkstore.Direct, *os.File, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	e := x.m[k]
	if e == nil {
		return nil, nil, false
	}
	d := e.Value.(*directChunk).d
	p := x.files[packOf{k.server, d.Disk, d.Pack}]
	if p == nil {
		return nil, nil, false
	}
	x.lru.MoveToFront(e)
	p.used = time.Now()
	return d, p.f, true
}

func (x *direct) ask(ctx context.Context, a meta.Address, k directKey) (*chunkstore.Direct, *os.File) {
	x.mu.Lock()
	not := x.closed || time.Now().Before(x.not[a.ID])
	x.mu.Unlock()
	if not {
		return nil, nil
	}
	defer timing.Of("chunk direct, ask").Since(time.Now())
	d, err := x.n.Direct(ctx, a, k.h)
	if err != nil {
		if ctx.Err() == nil {
			x.refused(a.ID, directNot)
		}
		return nil, nil
	}
	of := packOf{a.ID, d.Disk, d.Pack}
	x.mu.Lock()
	p := x.files[of]
	x.mu.Unlock()
	if p == nil {
		f, err := x.n.OpenPack(ctx, d)
		if err != nil {
			if ctx.Err() == nil {
				x.refused(a.ID, directNever)
			}
			return nil, nil
		}
		x.mu.Lock()
		if p = x.files[of]; p != nil || x.closed {
			f.Close()
		} else {
			p = &packFile{f: f}
			x.files[of] = p
			if !x.running {
				x.running = true
				go x.run()
			}
		}
		x.mu.Unlock()
		if p == nil {
			return nil, nil
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	p.used = time.Now()
	x.drop(k)
	x.m[k] = x.lru.PushFront(&directChunk{k: k, d: &d.Direct})
	for x.size += d.Takes(); x.size > directBytes; {
		x.drop(x.lru.Back().Value.(*directChunk).k)
	}
	return &d.Direct, p.f
}

// drop is with x.mu held.
func (x *direct) drop(k directKey) {
	if e := x.m[k]; e != nil {
		x.size -= x.lru.Remove(e).(*directChunk).d.Takes()
		delete(x.m, k)
	}
}

func (x *direct) forget(k directKey) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.drop(k)
}

func (x *direct) refused(server string, d time.Duration) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.not[server] = time.Now().Add(d)
}

// note has the server told of a read, which counts them and knows by that which
// chunks are idle.
func (x *direct) note(a meta.Address, k directKey, n int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	u := x.used[a]
	if u == nil {
		u = &chunkstore.Used{}
		x.used[a] = u
	}
	u.Reads++
	u.Bytes += uint64(n)
	if e := x.m[k]; e != nil {
		if c := e.Value.(*directChunk); time.Since(c.told) >= directAgain {
			c.told = time.Now()
			u.Chunks = append(u.Chunks, chunkstore.UsedChunk{Hash: k.h, Disk: c.d.Disk})
		}
	}
}

// run tells what was read, and closes files that aren't used, or were removed:
// they would take room on the disk for as long as they are open.
func (x *direct) run() {
	t := time.NewTicker(directTell)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-x.c.ctx.Done():
			x.mu.Lock()
			x.closed = true
			for k, p := range x.files {
				p.f.Close()
				delete(x.files, k)
			}
			x.mu.Unlock()
			return
		}
		x.mu.Lock()
		told := x.used
		x.used = map[meta.Address]*chunkstore.Used{}
		for k, p := range x.files {
			if time.Since(p.used) > directIdle || removed(p.f) {
				p.f.Close()
				delete(x.files, k)
			}
		}
		over := len(x.files) == 0
		if over {
			x.running = false
		}
		x.mu.Unlock()
		for a, u := range told {
			ctx, cancel := context.WithTimeout(x.c.ctx, 2*time.Second)
			x.n.Used(ctx, a, u) // if it isn't there it counts nothing
			cancel()
		}
		if over {
			return
		}
	}
}
