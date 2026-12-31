package chunkstore

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/s2"
)

// A chunk's name says whether all of it is right, and nothing about a part. So
// that a few KB can be read without the rest, a store has a checksum of each
// block of a chunk: made in memory when all of it was checked against its name,
// the first time a part is asked for. They go along with the part, and who asked
// checks them too. Those of a large chunk are made as it is stored: it is looked
// at then anyway, and the disk of a virtual machine is read here and there at once.

const (
	// BlockSize is what parts of chunks are made of.
	BlockSize = 4 << 10
	// segment is how much is compressed by itself, see Pack.
	// Longer ones take 5 to 9% less room, but all of one is unpacked for each 4 KB.
	segment = 16 << 10
	// segmentWas is what it was until the end of 2026.
	segmentWas = 64 << 10
	// sumsKept is the default of Options.SumsBytes.
	sumsKept = 64 << 20
	// sumsFrom is how large a chunk has to be for that. Smaller ones are soon read.
	sumsFrom = 256 << 10
)

// Part is some blocks of a chunk.
type Part struct {
	Off  int // where in the chunk Data begins
	Size int // of the whole chunk
	Data []byte
	Sums []uint32 // of each block of Data, see BlockSum
}

// BlockSum is the checksum (CRC-32C) of a block. The chunk's name and the
// block's number are in it, so that a block from elsewhere isn't taken for it.
func BlockSum(h Hash, n int, block []byte) uint32 {
	var at [4]byte
	binary.BigEndian.PutUint32(at[:], uint32(n))
	return crc32.Update(crc32.Update(crc32.Checksum(h[:], table), table, at[:]), table, block)
}

func blockSums(h Hash, data []byte) []uint32 {
	l := make([]uint32, 0, (len(data)+BlockSize-1)/BlockSize)
	for off := 0; off < len(data); off += BlockSize {
		l = append(l, BlockSum(h, off/BlockSize, data[off:min(off+BlockSize, len(data))]))
	}
	return l
}

// Good checks a part of a chunk against its checksums.
func (p *Part) Good(h Hash) bool {
	if p.Off%BlockSize != 0 || p.Off+len(p.Data) > p.Size || len(p.Data)%BlockSize != 0 && p.Off+len(p.Data) != p.Size ||
		len(p.Sums) != (len(p.Data)+BlockSize-1)/BlockSize {
		return false
	}
	for n, sum := range p.Sums {
		if BlockSum(h, p.Off/BlockSize+n, p.Data[n*BlockSize:min((n+1)*BlockSize, len(p.Data))]) != sum {
			return false
		}
	}
	return true
}

// Blocks returns the blocks that a range of a chunk of a size is in.
func Blocks(off, n, size int) (from, to int) {
	return off &^ (BlockSize - 1), min((off+n+BlockSize-1)&^(BlockSize-1), size)
}

// cuts returns where in what Pack made each segment begins, and the
// end, and how long a segment is. It is nil if they can't be unpacked one by one,
// as in chunks stored before 0.4.0.
func cuts(b []byte) ([]uint32, int) {
	for _, segment := range []int{segment, segmentWas} {
		if l := cutsOf(b, segment); l != nil {
			return l, segment
		}
	}
	return nil, 0
}

func cutsOf(b []byte, segment int) []uint32 {
	size, s := binary.Uvarint(b)
	if s <= 0 || size > MaxSize {
		return nil
	}
	l := []uint32{uint32(s)}
	offset := 0 // of the last copy in this segment
	for d := 0; s < len(b); {
		var n int
		literal := b[s]&3 == 0
		need := func(k int) bool { return s+k <= len(b) }
		switch tag := b[s]; tag & 3 {
		case 0: // as it is
			x, k := int(tag>>2), 1
			if x >= 60 {
				k = x - 58
				if !need(k) {
					return nil
				}
				x = 0
				for i := k - 1; i > 0; i-- {
					x = x<<8 | int(b[s+i])
				}
			}
			n = x + 1
			if s += k + n; s > len(b) {
				return nil
			}
		case 1:
			if !need(2) {
				return nil
			}
			n = int(tag>>2)&7 + 4
			if o := int(tag&0xe0)<<3 | int(b[s+1]); o != 0 {
				offset = o
				s += 2
				break
			}
			switch k := n - 4; { // the same offset as before, and other lengths
			case k < 5:
				s += 2
			case !need(k - 2):
				return nil
			case k == 5:
				n = int(b[s+2]) + 8
				s += 3
			case k == 6:
				n = int(binary.LittleEndian.Uint16(b[s+2:])) + 1<<8 + 4
				s += 4
			default:
				n = int(b[s+2]) | int(b[s+3])<<8 | int(b[s+4])<<16
				n += 1<<16 + 4
				s += 5
			}
		case 2:
			if !need(3) {
				return nil
			}
			n, offset = int(tag>>2)+1, int(binary.LittleEndian.Uint16(b[s+1:]))
			s += 3
		case 3:
			if !need(5) {
				return nil
			}
			n, offset = int(tag>>2)+1, int(binary.LittleEndian.Uint32(b[s+1:]))
			s += 5
		}
		in := d % segment
		if in+n > segment || !literal && (offset == 0 || offset > in) {
			return nil // it needs something of another segment
		}
		if d += n; d%segment == 0 || s == len(b) {
			l, offset = append(l, uint32(s)), 0
		}
		if d > int(size) {
			return nil
		}
	}
	if len(l) != (int(size)+segment-1)/segment+1 {
		return nil
	}
	return l
}

// known is what is remembered of a stored chunk to read parts of it.
type known struct {
	size    int // of the content
	sums    []uint32
	stored  uint32
	packed  bool
	cuts    []uint32
	segment int
	at      atomic.Pointer[place] // where it was last, so that the index needn't be asked
}

func know(h Hash, data, b []byte, packed bool) *known {
	k := &known{size: len(data), sums: blockSums(h, data), stored: uint32(len(b)), packed: packed}
	if packed {
		k.cuts, k.segment = cuts(b)
	}
	return k
}

func (k *known) takes() int64 { return int64(4*len(k.sums)+4*len(k.cuts)) + 250 }

// sums keeps what is known of the chunks that parts were read of last.
type sums struct {
	mu   sync.Mutex
	max  int64
	size int64
	lru  *list.List
	m    map[Hash]*list.Element
	// making is held while a chunk's are made, by its hash.
	making [64]sync.Mutex
}

type knownOf struct {
	h Hash
	k *known
}

func newSums(max int64) *sums {
	return &sums{max: max, lru: list.New(), m: map[Hash]*list.Element{}}
}

func (s *sums) get(h Hash) *known {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.m[h]; e != nil {
		s.lru.MoveToFront(e)
		return e.Value.(*knownOf).k
	}
	return nil
}

func (s *sums) drop(h Hash) {
	if e := s.m[h]; e != nil {
		s.size -= s.lru.Remove(e).(*knownOf).k.takes()
		delete(s.m, h)
	}
}

func (s *sums) forget(h Hash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop(h)
}

func (s *sums) put(h Hash, k *known) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop(h)
	s.m[h] = s.lru.PushFront(&knownOf{h, k})
	for s.size += k.takes(); s.size > s.max && s.lru.Len() > 1; {
		s.drop(s.lru.Back().Value.(*knownOf).h)
	}
}

func (s *store) GetPart(h Hash, off, n int) (*Part, error) {
	if off < 0 || n <= 0 {
		return nil, ErrRange
	}
	if err := s.enter(); err != nil {
		return nil, err
	}
	defer s.closeM.RUnlock()
	if k := s.sums.get(h); k != nil {
		p, err := s.part(h, k, off, n)
		if err != nil || p != nil {
			return p, err
		}
	}
	m := &s.sums.making[h[0]%64]
	m.Lock()
	defer m.Unlock()
	if k := s.sums.get(h); k != nil { // made meanwhile
		if p, err := s.part(h, k, off, n); err != nil || p != nil {
			return p, err
		}
	}
	k, data, err := s.look(h)
	if err != nil {
		return nil, err
	}
	from, to := Blocks(off, n, k.size)
	if from >= to {
		return nil, ErrRange
	}
	return k.part(from, append(make([]byte, 0, to-from), data[from:to]...)), nil
}

// look reads and checks all of a chunk, and remembers what parts need.
func (s *store) look(h Hash) (*known, []byte, error) {
	data, b, packed, at, err := s.read(h)
	if err != nil {
		return nil, nil, err
	}
	k := know(h, data, b, packed)
	k.at.Store(&at)
	s.sums.put(h, k)
	return k, data, nil
}

// ErrRange is for a part that is beyond the end of its chunk.
var ErrRange = errors.New("chunkstore: a part beyond the end of a chunk")

// PartOf returns the part of a chunk that is whole and good, nil if there is none.
func PartOf(h Hash, data []byte, off, n int) *Part {
	from, to := Blocks(off, n, len(data))
	if from >= to {
		return nil
	}
	k := &known{size: len(data), sums: blockSums(h, data)}
	return k.part(from, data[from:to:to])
}

func (k *known) part(from int, data []byte) *Part {
	return &Part{Off: from, Size: k.size, Data: data, Sums: k.sums[from/BlockSize : (from+len(data)+BlockSize-1)/BlockSize]}
}

// part reads blocks of a chunk. It returns nil if they aren't as known: then all
// of it has to be looked at, as it may be stored in another way now.
func (s *store) part(h Hash, k *known, off, n int) (*Part, error) {
	from, to := Blocks(off, n, k.size)
	if from >= to {
		return nil, ErrRange
	}
	var b []byte
	at, end, first := k.where(from, to)
	if k.packed {
		buf := segmentBufs.Get().(*[]byte)
		defer segmentBufs.Put(buf)
		if cap(*buf) < int(end-at) {
			*buf = make([]byte, end-at)
		}
		b = (*buf)[:end-at]
	} else {
		b = make([]byte, end-at)
	}
	// Mostly it is where it was. If it isn't, what is there now fails the check.
	if was := k.at.Load(); was != nil && s.readAt(*was, b, int64(at)) {
		if p := k.unpack(h, b, at, first, from, to); p != nil {
			return p, nil
		}
	}
	same := false
	e, err := s.stored(h, func(e *entry, f *os.File) error {
		if same = e.size == k.stored && e.packed == k.packed; !same {
			return nil
		}
		k.at.Store(&place{e.pack, int64(e.at)})
		s.reads.Add(1)
		_, err := f.ReadAt(b, int64(e.at)+int64(at))
		return err
	})
	if e == nil {
		return nil, err // it isn't there at all
	}
	if err != nil || !same {
		return nil, nil
	}
	return k.unpack(h, b, at, first, from, to), nil
}

// where returns what of a stored chunk is needed for the blocks between two
// places of its content, and the segment that begins with.
func (k *known) where(from, to int) (at, end uint32, first int) {
	switch {
	case !k.packed:
		return uint32(from), uint32(to), 0
	case k.cuts == nil:
		return 0, k.stored, 0
	}
	first = from / k.segment
	return k.cuts[first], k.cuts[(to+k.segment-1)/k.segment], first
}

// readAt reads from a pack, off bytes after a place, if the pack is still there.
func (s *store) readAt(at place, b []byte, off int64) bool {
	s.mu.RLock()
	p := s.packs[at.pack]
	s.mu.RUnlock()
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.gone {
		return false
	}
	s.reads.Add(1)
	_, err := p.f.ReadAt(b, at.at+off)
	return err == nil
}

// unpack returns the blocks between two places of the content, of which b is what
// is stored from at on, beginning with a segment. It is nil if they aren't good.
func (k *known) unpack(h Hash, b []byte, at uint32, first, from, to int) *Part {
	if k.packed {
		if k.cuts == nil {
			var err error
			if b, err = Unpack(b); err != nil || len(b) != k.size {
				return nil
			}
			b = b[from:to:to]
		} else {
			segment, start := k.segment, first*k.segment
			buf := segmentBufs.Get().(*[]byte)
			defer segmentBufs.Put(buf)
			n := min((to+segment-1)/segment*segment, k.size) - start
			if cap(*buf) < n {
				*buf = make([]byte, n)
			}
			out := (*buf)[:n]
			for i := first; i*segment < to; i++ {
				if !unpackSegment(out[i*segment-start:min((i+1)*segment-start, len(out))], b[k.cuts[i]-at:k.cuts[i+1]-at]) {
					return nil
				}
			}
			b = bytes.Clone(out[from-start : to-start])
		}
	}
	if p := k.part(from, b); p.Good(h) {
		return p
	}
	return nil
}

var segmentBufs = sync.Pool{New: func() any { return new([]byte) }}

// unpackSegment fills out with what a segment is.
func unpackSegment(out, b []byte) bool {
	buf := segmentBufs.Get().(*[]byte)
	defer segmentBufs.Put(buf)
	*buf = append(binary.AppendUvarint((*buf)[:0], uint64(len(out))), b...)
	got, err := s2.Decode(out, *buf)
	return err == nil && len(got) == len(out)
}
