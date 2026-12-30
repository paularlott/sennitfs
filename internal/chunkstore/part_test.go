package chunkstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/klauspost/compress/s2"
)

// mixed is partly noise and partly not, as files are.
func mixed(r *rand.Rand, size int) []byte {
	b := make([]byte, 0, size)
	for len(b) < size {
		n := min(1+r.IntN(1<<r.IntN(19)), size-len(b))
		switch r.IntN(4) {
		case 0:
			for range n {
				b = append(b, byte(r.Uint32()))
			}
		case 1:
			b = append(b, text(r.IntN(50), n)...)
		case 2:
			b = append(b, make([]byte, n)...)
		default: // again what was somewhere before
			for from := r.IntN(len(b) + 1); n > 0 && from < len(b); n-- {
				b = append(b, b[from])
				from++
			}
		}
	}
	return b
}

// packedWas is what Pack made when segments were longer.
func packedWas(data []byte) []byte {
	b := binary.AppendUvarint(nil, uint64(len(data)))
	for ; len(data) > 0; data = data[min(segmentWas, len(data)):] {
		s := s2.Encode(nil, data[:min(segmentWas, len(data))])
		_, n := binary.Uvarint(s)
		b = append(b, s[n:]...)
	}
	return b
}

// What Pack makes can be unpacked whole by S2 itself, and one segment at a time.
func TestSegments(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	packed := 0
	for n := range 400 {
		size := 1 + r.IntN(1<<20)
		if n%10 == 0 {
			size = (1 + r.IntN(16)) * segment
		}
		data := mixed(r, size)
		b := Pack(data)
		if n%2 == 1 { // as it was once
			b = packedWas(data)
		}
		if b == nil {
			continue
		}
		packed++
		if whole, err := s2.Decode(nil, b); err != nil || !bytes.Equal(whole, data) {
			t.Fatalf("%d bytes: S2 can't unpack them: %v", size, err)
		}
		l, segment := cuts(b)
		if len(l) != (size+segment-1)/segment+1 {
			t.Fatalf("%d bytes have %d cuts", size, len(l))
		}
		for i := range l[1:] {
			want := data[i*segment : min((i+1)*segment, size)]
			got := make([]byte, len(want))
			if !unpackSegment(got, b[l[i]:l[i+1]]) || !bytes.Equal(got, want) {
				t.Fatalf("%d bytes: segment %d isn't right", size, i)
			}
		}
		// Whatever is in it, looking for cuts must not fail badly.
		for range 20 {
			bad := bytes.Clone(b[:1+r.IntN(len(b))])
			bad[r.IntN(len(bad))] = byte(r.Uint32())
			cuts(bad)
		}
	}
	if packed < 100 {
		t.Fatalf("only %d were compressed", packed)
	}
}

func wantPart(t *testing.T, s Store, h Hash, data []byte, off, n int) {
	t.Helper()
	p, err := s.GetPart(h, off, n)
	if err != nil {
		t.Fatalf("%d bytes from %d: %v", n, off, err)
	}
	from, to := Blocks(off, n, len(data))
	if p.Off != from || p.Size != len(data) || !p.Good(h) || !bytes.Equal(p.Data, data[from:to]) {
		t.Fatalf("%d bytes from %d of %d aren't right: %d from %d", n, off, len(data), len(p.Data), p.Off)
	}
	// The same read by another process.
	d, err := s.Direct(h)
	check(t, err)
	f, err := s.OpenPack(d.Pack)
	check(t, err)
	defer f.Close()
	if !d.Good() {
		t.Fatal("how it is stored isn't good")
	}
	q := d.Part(h, f, off, n)
	if q == nil || q.Off != p.Off || q.Size != p.Size || !bytes.Equal(q.Data, p.Data) || !slices.Equal(q.Sums, p.Sums) {
		t.Fatalf("%d bytes from %d aren't the same when read directly", n, off)
	}
	if _, err := f.Write([]byte{0}); err == nil {
		t.Fatal("whoever reads directly can write")
	}
}

func TestParts(t *testing.T) {
	dir, o := t.TempDir(), options()
	o.PackSize, o.SumsBytes = 4<<20, 8000 // some have to be made again and again
	s := open(t, dir, o)
	r := rand.New(rand.NewPCG(3, 4))
	noise, _ := random(1 << 20)
	short, _ := random(5000)
	type chunk struct {
		what   string
		data   []byte
		stored []byte // compressed
	}
	old := text(3, 1<<20)
	chunks := []chunk{
		{"plain", noise, nil}, {"short", short, nil}, {"one byte", []byte{7}, nil},
		{"packed", text(1, 1<<20), Pack(text(1, 1<<20))}, {"packed, odd length", text(2, 700_001), Pack(text(2, 700_001))},
		{"packed, short", text(4, 9000), Pack(text(4, 9000))},
		{"packed as before 0.4.0", old, s2.Encode(nil, old)},
	}
	if l, _ := cuts(chunks[6].stored); l != nil {
		t.Fatal("the old one can be cut, so this tests nothing")
	}
	var stamps []Stamp
	for _, c := range chunks {
		var st Stamp
		var err error
		if c.stored != nil {
			st, err = s.PutPacked(Sum(c.data), c.stored)
		} else {
			st, err = s.Put(Sum(c.data), c.data)
		}
		check(t, err)
		stamps = append(stamps, st)
	}
	all := func(when string) {
		t.Helper()
		t.Log(when)
		for range 40 {
			for _, c := range chunks {
				h, size := Sum(c.data), len(c.data)
				off := r.IntN(size)
				wantPart(t, s, h, c.data, off, 1+r.IntN(1<<r.IntN(20)))
				wantPart(t, s, h, c.data, 0, size)
				wantPart(t, s, h, c.data, size-1, 1<<20)
				if _, err := s.GetPart(h, size+BlockSize, 1); err == nil {
					t.Fatalf("%s: there is something beyond the end", c.what)
				}
			}
		}
		if s.sums.size > o.SumsBytes {
			t.Errorf("%d bytes of checksums are kept", s.sums.size)
		}
	}
	all("stored")
	check(t, s.Close())
	s = open(t, dir, o)
	all("opened again")
	check(t, s.Close())
	check(t, os.RemoveAll(filepath.Join(dir, indexName)))
	s = open(t, dir, o)
	all("index made again")

	// Moved to another pack.
	for range 12 {
		b, h := random(1 << 20)
		st, err := s.Put(h, b)
		check(t, err)
		check(t, s.Delete(h, st))
	}
	was := s.packs[1]
	check(t, s.Reclaim(context.Background()))
	if s.packs[1] == was {
		t.Fatal("nothing was compacted, so this tests nothing")
	}
	all("compacted")

	// The same content stored in another way: what is known of it is of no use.
	h := Sum(chunks[3].data)
	wantPart(t, s, h, chunks[3].data, 5000, 100)
	check(t, s.Delete(h, stamps[3]))
	if _, err := s.GetPart(h, 0, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted: %v", err)
	}
	put(t, s, chunks[3].data)
	all("stored in another way")
	if _, err := s.GetPart(Hash{1}, 0, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("never stored: %v", err)
	}
}

// Damage is never returned, whether it came before or after the checksums were
// made. It doesn't keep other parts from being read.
func TestDamagedParts(t *testing.T) {
	s := open(t, t.TempDir(), options())
	noise, _ := random(1 << 20)
	b := text(1, 1<<20)
	for _, c := range []struct {
		what   string
		data   []byte
		stored []byte
	}{{"plain", noise, nil}, {"packed", b, Pack(b)}, {"packed as before 0.4.0", text(2, 1<<20), s2.Encode(nil, text(2, 1<<20))}} {
		h, size := Sum(c.data), len(c.data)
		put := func() {
			t.Helper()
			var err error
			if c.stored != nil {
				size = len(c.stored)
				_, err = s.PutPacked(h, c.stored)
			} else {
				_, err = s.Put(h, c.data)
			}
			check(t, err)
		}
		put()
		wantPart(t, s, h, c.data, 0, 1) // makes them
		d, err := s.Direct(h)
		check(t, err)
		pack, err := s.OpenPack(d.Pack)
		check(t, err)
		defer pack.Close()
		damage(t, s, h, int64(size/2))
		bad, badDirect := 0, 0
		for off := 0; off < len(c.data); off += BlockSize {
			if p := d.Part(h, pack, off, BlockSize); p == nil {
				badDirect++
			} else if !bytes.Equal(p.Data, c.data[off:off+BlockSize]) {
				t.Fatalf("%s: damaged content was read directly", c.what)
			}
			p, err := s.GetPart(h, off, BlockSize)
			if errors.Is(err, ErrCorrupt) {
				bad++
			} else if err != nil {
				t.Fatal(err)
			} else if !p.Good(h) || !bytes.Equal(p.Data, c.data[off:off+BlockSize]) {
				t.Fatalf("%s: damaged content was returned", c.what)
			}
		}
		if badDirect == 0 {
			t.Errorf("%s: read directly nothing is damaged", c.what)
		}
		if bad == 0 || c.stored == nil && bad != 1 {
			t.Errorf("%s: %d blocks are damaged", c.what, bad)
		}
		s.sums = newSums(sumsKept)
		if _, err := s.GetPart(h, 0, 1); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s, damaged before it was first read: %v", c.what, err)
		}
		put() // that repairs it
		wantPart(t, s, h, c.data, 0, len(c.data))
	}
}

// Whoever gets a part finds out if it isn't what was asked for.
func TestPartGood(t *testing.T) {
	data, h := random(3*BlockSize + 100)
	sums := blockSums(h, data)
	good := func() *Part {
		return &Part{Off: BlockSize, Size: len(data), Data: slices.Clone(data[BlockSize:]), Sums: slices.Clone(sums[1:])}
	}
	if !good().Good(h) {
		t.Fatal("a good one isn't")
	}
	for what, change := range map[string]func(p *Part){
		"a bit":          func(p *Part) { p.Data[5000] ^= 1 },
		"a sum":          func(p *Part) { p.Sums[2]++ },
		"another place":  func(p *Part) { p.Off = 0 },
		"cut off":        func(p *Part) { p.Data = p.Data[:len(p.Data)-1] },
		"a block less":   func(p *Part) { p.Data = p.Data[:BlockSize] },
		"beyond the end": func(p *Part) { p.Size = 2 * BlockSize },
		"blocks the other way": func(p *Part) {
			copy(p.Data, data[2*BlockSize:3*BlockSize])
			copy(p.Data[BlockSize:], data[BlockSize:2*BlockSize])
		},
		"and their sums with them": func(p *Part) { copy(p.Data, data[2*BlockSize:3*BlockSize]); p.Sums[0] = sums[2] },
	} {
		if p := good(); true {
			if change(p); p.Good(h) {
				t.Errorf("%s: it wasn't noticed", what)
			}
		}
	}
	if good().Good(Sum(nil)) {
		t.Error("it is taken for another chunk's")
	}
}

func BenchmarkPack(b *testing.B) {
	noise, _ := random(1 << 20)
	r := rand.New(rand.NewPCG(1, 2))
	for what, data := range map[string][]byte{"noise": noise, "text": text(1, 1<<20), "mixed": mixed(r, 1<<20)} {
		b.Run(what, func(b *testing.B) {
			b.SetBytes(1 << 20)
			n := 0
			for b.Loop() {
				n = len(Pack(data))
			}
			b.ReportMetric(float64(n), "size")
		})
		b.Run(what+" in one", func(b *testing.B) {
			b.SetBytes(1 << 20)
			n, buf := 0, make([]byte, s2.MaxEncodedLen(1<<20))
			for b.Loop() {
				n = len(s2.Encode(buf, data))
			}
			b.ReportMetric(float64(n), "size")
		})
	}
}

func BenchmarkGetPart(b *testing.B) {
	noise, _ := random(1 << 20)
	for what, stored := range map[string][]byte{"plain": nil, "packed": Pack(text(1, 1<<20)), "packed old": s2.Encode(nil, text(1, 1<<20))} {
		s := open(b, b.TempDir(), options())
		h := Sum(noise)
		if stored != nil {
			h = Sum(text(1, 1<<20))
			s.PutPacked(h, stored)
		} else {
			s.Put(h, noise)
		}
		b.Run(what, func(b *testing.B) {
			for b.Loop() {
				if _, err := s.GetPart(h, rand.IntN(1<<20), 1); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// What was deleted is good or nothing to one who has its file open.
func TestDirectDeleted(t *testing.T) {
	s := open(t, t.TempDir(), options())
	data, h := random(100_000)
	st := put(t, s, data)
	d, err := s.Direct(h)
	check(t, err)
	f, err := s.OpenPack(d.Pack)
	check(t, err)
	defer f.Close()
	check(t, s.Delete(h, st))
	for range 10 {
		b, _ := random(100_000)
		put(t, s, b)
	}
	check(t, s.Reclaim(context.Background()))
	if p := d.Part(h, f, 5000, 5000); p != nil && !bytes.Equal(p.Data, data[4096:12288]) {
		t.Fatal("something else was read")
	}
	if _, err := s.Direct(h); !errors.Is(err, ErrNotFound) {
		t.Fatalf("it is still told where it was: %v", err)
	}
}
