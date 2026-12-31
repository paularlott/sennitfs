package meta

import (
	"encoding/binary"
	"maps"
	"slices"
	"sync"
)

// The records of chunks and chunk servers are read far more often than any other.
// These read them without reflection, or not again. What is stored is the same.

// packed reads msgpack. After anything that isn't what is expected bad is set, and
// msgpack itself is to read all of it: it takes more than what is written here.
type packed struct {
	b   []byte
	bad bool
}

func (p *packed) take(n int) []byte {
	if p.bad || n > len(p.b) {
		p.bad = true
		return nil
	}
	b := p.b[:n]
	p.b = p.b[n:]
	return b
}

func (p *packed) byte() byte {
	if b := p.take(1); b != nil {
		return b[0]
	}
	return 0
}

// uint is a number that isn't negative.
func (p *packed) uint() uint64 {
	c := p.byte()
	if c < 0x80 {
		return uint64(c)
	}
	var b [8]byte
	switch c {
	case 0xcc, 0xcd, 0xce, 0xcf:
		n := 1 << (c - 0xcc)
		copy(b[8-n:], p.take(n))
	default:
		p.bad = true
	}
	return binary.BigEndian.Uint64(b[:])
}

func (p *packed) int64() int64 {
	n := p.uint()
	if n > 1<<63-1 {
		p.bad = true
	}
	return int64(n)
}

func (p *packed) uint32() uint32 {
	n := p.uint()
	if n > 1<<32-1 {
		p.bad = true
	}
	return uint32(n)
}

// text is a string, not copied.
func (p *packed) text() []byte {
	switch c := p.byte(); {
	case c&0xe0 == 0xa0:
		return p.take(int(c & 0x1f))
	case c == 0xd9:
		return p.take(int(p.byte()))
	}
	p.bad = true
	return nil
}

func (p *packed) bytes(to []byte) {
	if p.byte() != 0xc4 || int(p.byte()) != len(to) {
		p.bad = true
	}
	copy(to, p.take(len(to)))
}

func (p *packed) fields() int {
	c := p.byte()
	if c&0xf0 != 0x80 {
		p.bad = true
	}
	return int(c & 0x0f)
}

// list is how many there are of a few, -1 for no list at all.
func (p *packed) list() int {
	c := p.byte()
	if c == 0xc0 {
		return -1
	}
	if c&0xf0 != 0x90 {
		p.bad = true
	}
	return int(c & 0x0f)
}

// name is a field of one letter.
func (p *packed) name() byte {
	if t := p.text(); len(t) == 1 {
		return t[0]
	}
	p.bad = true
	return 0
}

func unpackChunk(b []byte) *Chunk {
	if c, ok := fastChunk(b); ok {
		return c
	}
	return unpack[Chunk](b)
}

func fastChunk(b []byte) (*Chunk, bool) {
	p := &packed{b: b}
	c := &Chunk{}
	for n := p.fields(); n > 0 && !p.bad; n-- {
		switch p.name() {
		case 's':
			c.Size = p.uint32()
		case 'z':
			c.Unused = p.int64()
		case 'u':
			k := p.list()
			if k < 0 || p.bad {
				c.Uses = nil
				continue
			}
			c.Uses = make([]Use, k)
			for i := range c.Uses {
				u := &c.Uses[i]
				for f := p.fields(); f > 0 && !p.bad; f-- {
					switch p.name() {
					case 'b':
						u.Bucket = p.uint32()
					case 'n':
						u.N = p.uint()
					case 'a':
						u.At = p.int64()
					default:
						p.bad = true
					}
				}
			}
		case 'c':
			k := p.list()
			if k < 0 || p.bad {
				c.Copies = nil
				continue
			}
			c.Copies = make([]Copy, k)
			for i := range c.Copies {
				x := &c.Copies[i]
				for f := p.fields(); f > 0 && !p.bad; f-- {
					switch p.name() {
					case 's':
						x.Server = string(p.text())
					case 'd':
						x.Disk = string(p.text())
					case 't':
						p.bytes(x.Stamp[:])
					default:
						p.bad = true
					}
				}
			}
		default:
			p.bad = true
		}
	}
	return c, !p.bad && len(p.b) == 0
}

// serversRead has chunk servers' records by what is stored for them. There are few,
// and they hardly ever change.
var serversRead struct {
	sync.RWMutex
	m map[string]*Server
}

const serversKept = 1000

// serverOf reads a record. The answer is others' too and must stay as it is.
func serverOf(b []byte) *Server {
	r := &serversRead
	r.RLock()
	s := r.m[string(b)]
	r.RUnlock()
	if s != nil {
		return s
	}
	s = unpack[Server](b)
	r.Lock()
	defer r.Unlock()
	if r.m == nil || len(r.m) >= serversKept {
		r.m = map[string]*Server{}
	}
	r.m[string(b)] = s
	return s
}

// clone is one that may be changed.
func (s *Server) clone() *Server {
	x := *s
	x.Disks, x.DrainDisks, x.Tags = slices.Clone(s.Disks), slices.Clone(s.DrainDisks), slices.Clone(s.Tags)
	x.DiskTags = maps.Clone(s.DiskTags)
	for id, l := range x.DiskTags {
		x.DiskTags[id] = slices.Clone(l)
	}
	return &x
}
