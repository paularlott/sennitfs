package meta

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
)

// Many layers put on a piece at once come to the same as one after the other, and
// each chunk's copies are those of that chunk.
func TestPlaceAdd(t *testing.T) {
	copyOf := func(h Hash) []Copy { return []Copy{{Server: string(h[:2]), Disk: "d"}} }
	for round := range 20_000 {
		const size = 16
		hash := func() (h Hash) {
			h[0], h[1] = 'a'+byte(rand.IntN(26)), 'a'+byte(rand.IntN(26))
			return h
		}
		var p Place
		if rand.IntN(4) > 0 {
			p.Piece.Hash, p.Piece.Size = hash(), uint32(1+rand.IntN(size))
			p.Copies = copyOf(p.Piece.Hash)
		}
		one := p.Piece
		seq := uint64(1)
		for range 3 {
			var l []Layer
			for range rand.IntN(5) {
				off := rand.IntN(size)
				x := Layer{Seq: seq, Hash: hash(), Off: uint32(off), Len: uint32(1 + rand.IntN(size-off)), Size: size}
				if rand.IntN(3) == 0 {
					x.Off, x.Size = 0, x.Len // a whole chunk
				}
				l = append(l, x)
				seq++
			}
			before := slices.Clone(p.Piece.Layers)
			was := p.Piece.Layers
			p.Add(l, copyOf)
			if !slices.Equal(before, was) {
				t.Fatal("the old list was changed")
			}
			for _, x := range l {
				one.Add(x)
			}
			if len(one.Layers) != len(p.Piece.Layers) || len(one.Layers) > 0 && !reflect.DeepEqual(one, p.Piece) || one.ID() != p.Piece.ID() {
				t.Fatalf("round %d: %+v, not %+v", round, p.Piece, one)
			}
			p.Chunks(func(h Hash, c []Copy) {
				if !reflect.DeepEqual(c, copyOf(h)) {
					t.Fatalf("round %d: chunk %s is said to be at %v", round, h[:2], c)
				}
			})
		}
	}
}
