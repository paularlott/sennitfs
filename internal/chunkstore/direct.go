package chunkstore

import (
	"io"
	"os"
	"slices"
)

// Direct is all that another process on this machine needs to read parts of a
// chunk by itself from the pack it is in, and to check them: so what is there by
// now doesn't matter. The pack is as it was, or has been removed.
type Direct struct {
	Disk    string // Store.ID
	Pack    uint32
	At      int64 // where in the pack it begins
	Stored  uint32
	Size    int
	Packed  bool
	Segment int
	Cuts    []uint32
	Sums    []uint32
}

// Direct returns where a chunk is, after it was checked once.
func (s *store) Direct(h Hash) (*Direct, error) {
	if err := s.enter(); err != nil {
		return nil, err
	}
	defer s.closeM.RUnlock()
	k := s.sums.get(h)
	if k != nil {
		// It may have been moved since, or stored in another way.
		e, err := s.lookup(s.db, h)
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, ErrNotFound
		}
		if e.pack == 0 || e.size != k.stored || e.packed != k.packed {
			k = nil
		} else {
			k.at.Store(&place{e.pack, int64(e.at)})
		}
	}
	if k == nil {
		m := &s.sums.making[h[0]%64]
		m.Lock()
		defer m.Unlock()
		var err error
		if k, _, err = s.look(h); err != nil {
			return nil, err
		}
	}
	at := k.at.Load()
	return &Direct{Disk: s.ID(), Pack: at.pack, At: at.at, Stored: k.stored, Size: k.size, Packed: k.packed, Segment: k.segment, Cuts: k.cuts, Sums: k.sums}, nil
}

// OpenPack opens a pack for reading, and nothing else.
func (s *store) OpenPack(id uint32) (*os.File, error) {
	if err := s.enter(); err != nil {
		return nil, err
	}
	defer s.closeM.RUnlock()
	return os.Open(s.packPath(id))
}

// Good says whether what came from elsewhere can be used at all.
func (d *Direct) Good() bool {
	if d.Size <= 0 || d.Size > MaxSize || len(d.Sums) != (d.Size+BlockSize-1)/BlockSize || d.Stored > MaxSize || d.At < 0 {
		return false
	}
	if !d.Packed {
		return int(d.Stored) == d.Size
	}
	return len(d.Cuts) == 0 || d.Segment > 0 && len(d.Cuts) == (d.Size+d.Segment-1)/d.Segment+1 &&
		slices.IsSorted(d.Cuts) && d.Cuts[len(d.Cuts)-1] <= d.Stored
}

// Part reads the blocks that n bytes from off on are in. It is nil if they can't
// be read, or aren't good.
func (d *Direct) Part(h Hash, pack io.ReaderAt, off, n int) *Part {
	from, to := Blocks(off, n, d.Size)
	if from >= to || from < 0 {
		return nil
	}
	k := &known{size: d.Size, sums: d.Sums, stored: d.Stored, packed: d.Packed, segment: d.Segment, cuts: d.Cuts}
	if len(k.cuts) == 0 {
		k.cuts = nil
	}
	at, end, first := k.where(from, to)
	b := make([]byte, end-at)
	if _, err := pack.ReadAt(b, d.At+int64(at)); err != nil {
		return nil
	}
	return k.unpack(h, b, at, first, from, to)
}

// Takes is about how much memory it needs.
func (d *Direct) Takes() int64 { return int64(4*(len(d.Sums)+len(d.Cuts))) + 400 }

type (
	// Located is a Direct, and where the open pack is to be had.
	Located struct {
		Direct
		Socket string
		Ticket []byte
	}
	// Used tells a chunk server what was read without asking it.
	Used struct {
		Reads, Bytes uint64
		Chunks       []UsedChunk
	}
	UsedChunk struct {
		Hash Hash
		Disk string
	}
)
