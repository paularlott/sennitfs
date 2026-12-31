package meta

import (
	"encoding/binary"
	"slices"

	"github.com/paularlott/sennitfs/internal/chunkstore"
)

// Layer is a part of a piece that was changed: Len bytes from Off on are those
// from At on in the chunk Hash, which has Size bytes. One such chunk can hold
// the changes of many pieces, and is used by each layer that refers to it.
type Layer struct {
	Off  uint32 `msgpack:"o"`
	Len  uint32 `msgpack:"n"`
	At   uint32 `msgpack:"a"`
	Size uint32 `msgpack:"s"`
	Hash Hash   `msgpack:"h"`
	Seq  uint64 `msgpack:"q,omitempty"` // the log entry it came with
}

const (
	// MaxLayers is the most a piece can have. The client that adds them makes one
	// chunk of them long before that: see its fold.go.
	MaxLayers = 256
	// MaxLayerChunk is the most changed bytes in one chunk.
	MaxLayerChunk = 4 << 20

	layerLen = 24 + len(Hash{})
)

func (l Layer) end() uint32 { return l.Off + l.Len }

// End is where the piece's content ends.
func (p *Piece) End() uint32 {
	n := p.Size
	for _, l := range p.Layers {
		n = max(n, l.end())
	}
	return n
}

// ID names what the piece is made of: for a plain chunk its hash.
func (p *Piece) ID() Hash {
	if len(p.Layers) == 0 {
		return p.Hash
	}
	return chunkstore.Sum(encodePiece(*p))
}

// Add puts a layer on top, and takes out what can't be seen below it any more.
// If the layer is all there is and a whole chunk, it is the piece's.
func (p *Piece) Add(l Layer) (gone []Hash) {
	var keep []Layer // a new list, as the old one can be somebody else's
	for _, x := range p.Layers {
		if l.Off <= x.Off && l.end() >= x.end() {
			gone = append(gone, x.Hash)
		} else {
			keep = append(keep, x)
		}
	}
	p.Layers = append(keep, l)
	if p.Size > 0 && l.Off == 0 && l.Len >= p.Size {
		gone = append(gone, p.Hash)
		p.Hash, p.Size = Hash{}, 0
	}
	if p.Size == 0 && len(p.Layers) == 1 && l.Off == 0 && l.At == 0 && l.Len == l.Size {
		p.Hash, p.Size, p.Layers, p.Stamp = l.Hash, l.Size, nil, 0
	} else if p.Stamp == 0 {
		p.Stamp = l.Seq
	}
	return gone
}

// encodePiece: a plain chunk is its size and hash. Layers follow.
func encodePiece(p Piece) []byte {
	b := append(binary.BigEndian.AppendUint32(make([]byte, 0, 12+len(p.Hash)+layerLen*len(p.Layers)), p.Size), p.Hash[:]...)
	if len(p.Layers) > 0 {
		b = binary.BigEndian.AppendUint64(b, p.Stamp)
	}
	for _, l := range p.Layers {
		b = binary.BigEndian.AppendUint64(b, l.Seq)
		for _, n := range [...]uint32{l.Off, l.Len, l.At, l.Size} {
			b = binary.BigEndian.AppendUint32(b, n)
		}
		b = append(b, l.Hash[:]...)
	}
	return b
}

func decodePiece(idx uint64, v []byte) Piece {
	p := Piece{Idx: idx, Size: binary.BigEndian.Uint32(v)}
	v = v[4+copy(p.Hash[:], v[4:]):]
	if len(v) > 0 {
		p.Stamp, v = be8u(v), v[8:]
		p.Layers = make([]Layer, 0, len(v)/layerLen)
	}
	for ; len(v) >= layerLen; v = v[layerLen:] {
		n := func(at int) uint32 { return binary.BigEndian.Uint32(v[at:]) }
		l := Layer{Seq: be8u(v), Off: n(8), Len: n(12), At: n(16), Size: n(20)}
		copy(l.Hash[:], v[24:])
		p.Layers = append(p.Layers, l)
	}
	return p
}

// chunkSize is what a file is cut in.
func (t *tx) chunkSize(i *Inode) uint32 {
	if i.ChunkSize != 0 {
		return i.ChunkSize
	}
	return t.info.ChunkSize
}

// addPiece and dropPiece count all chunks of a piece.
func (u *uses) addPiece(p Piece) {
	if p.Size > 0 {
		u.add(p.Hash, p.Size)
	}
	for _, l := range p.Layers {
		u.add(l.Hash, l.Size)
	}
}

func (u *uses) dropPiece(p Piece) {
	if p.Size > 0 {
		u.drop(p.Hash)
	}
	for _, l := range p.Layers {
		u.drop(l.Hash)
	}
}

// layer puts changed parts on top of pieces, whatever is there: of two that
// change the same place the later one wins, as on a disk.
func (t *tx) layer(u *uses, i *Inode, adds []Add, size *uint64) ([]Layered, *Error) {
	cs := t.chunkSize(i)
	var p Piece
	var out []Layered
	for n, a := range adds {
		if a.Idx > 1<<40 || a.Len == 0 || uint64(a.Off)+uint64(a.Len) > uint64(cs) || uint64(a.At)+uint64(a.Len) > uint64(a.Size) || a.Size > MaxLayerChunk {
			return nil, errf(Invalid, "change of piece %d", a.Idx)
		}
		if n == 0 || p.Idx != a.Idx {
			p, _ = t.piece(i.Ino, a.Idx)
			out = append(out, Layered{Idx: a.Idx})
		}
		a.Seq = t.index
		u.add(a.Hash, a.Size)
		for _, h := range p.Add(a.Layer) {
			u.drop(h)
		}
		if len(p.Layers) > MaxLayers {
			return nil, errf(Changed, "piece %d has too many changes", a.Idx)
		}
		*size = max(*size, a.Idx*uint64(cs)+uint64(p.End()))
		t.put(pieceKey(i.Ino, a.Idx), encodePiece(p))
		o := &out[len(out)-1]
		o.N, o.Bytes = len(p.Layers), 0
		for _, l := range p.Layers {
			o.Bytes += uint64(l.Len)
		}
	}
	return out, nil
}

// fold puts one chunk in the place of what a piece was made of when it was
// read. Changes made since stay on top. The content is the same after it, so
// nothing of the file is touched.
func fold(t *tx, r *Fold) (any, *Error) {
	i, err := t.file(r.Ino)
	if err != nil {
		return nil, err
	}
	p, ok := t.piece(i.Ino, r.Idx)
	if !ok || p.Stamp == 0 || p.Stamp != r.Stamp {
		return nil, errf(Changed, "piece %d", r.Idx)
	}
	if r.Size == 0 || r.Size > t.chunkSize(i) {
		return nil, errf(Invalid, "%d bytes", r.Size)
	}
	n := Piece{Idx: r.Idx, Hash: r.New, Size: r.Size}
	for _, l := range p.Layers {
		if l.Seq > r.Upto {
			n.Layers, n.Stamp = append(n.Layers, l), t.index
		}
	}
	u := t.newUses(i.Bucket, r.Receipts, r.Ticket)
	u.at = u.newest(p) // this isn't writing
	u.addPiece(n)
	u.dropPiece(p)
	if err := u.finish(); err != nil {
		return nil, err
	}
	t.put(pieceKey(i.Ino, r.Idx), encodePiece(n))
	return &Folded{n.Stamp}, nil
}

// Chunks calls fn with each chunk that the place needs.
func (p *Place) Chunks(fn func(h Hash, copies []Copy)) {
	if p.Piece.Size > 0 {
		fn(p.Piece.Hash, p.Copies)
	}
	for n, l := range p.Piece.Layers {
		var c []Copy
		if n < len(p.Layers) {
			c = p.Layers[n]
		}
		fn(l.Hash, c)
	}
}

// Add is Piece.Add for one layer after the other, with where their chunks are.
func (p *Place) Add(l []Layer, copies func(Hash) []Copy) {
	at := map[Hash][]Copy{}
	p.Chunks(func(h Hash, c []Copy) { at[h] = c })
	for _, x := range l {
		at[x.Hash] = copies(x.Hash)
		p.Piece.Add(x)
	}
	p.Copies = nil
	if p.Piece.Size > 0 {
		p.Copies = at[p.Piece.Hash] // it can be a layer's by now
	}
	p.Layers = make([][]Copy, len(p.Piece.Layers))
	for n, x := range p.Piece.Layers {
		p.Layers[n] = at[x.Hash]
	}
}

// lastPieces returns pieces from index first on, the last one first, until they
// have about max chunks, and says whether there are more.
func (t *tx) lastPieces(ino, first uint64, max int) (out []Piece, more bool) {
	it := t.iter(key(kPiece, be8(ino)))
	defer closeIter(it)
	n := 0
	for ok := it.Last(); ok; ok = it.Prev() {
		idx := be8u(it.Key()[9:])
		if idx < first {
			break
		}
		if n >= max {
			return out, true
		}
		v, err := it.ValueAndErr()
		if err != nil {
			panic(storeError{err})
		}
		p := decodePiece(idx, slices.Clone(v))
		n += 1 + len(p.Layers)
		out = append(out, p)
	}
	return out, false
}
