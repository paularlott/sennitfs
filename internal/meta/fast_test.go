package meta

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

func someChunk() *Chunk {
	num := func() uint64 { return rand.Uint64() >> rand.IntN(64) }
	c := &Chunk{Size: uint32(num()), Unused: int64(num() >> 1)}
	if rand.IntN(20) == 0 {
		c.Unused = -c.Unused
	}
	switch rand.IntN(8) {
	case 0:
	case 1:
		c.Uses, c.Copies = []Use{}, []Copy{}
	default:
		for range rand.IntN(18) {
			c.Uses = append(c.Uses, Use{uint32(num()), num(), int64(num()>>1) * int64(rand.IntN(2))})
		}
		for range rand.IntN(18) {
			x := Copy{Server: strings.Repeat("s", rand.IntN(40)), Disk: strings.Repeat("ü", rand.IntN(150))}
			for k := range x.Stamp {
				x.Stamp[k] = byte(rand.Uint32())
			}
			c.Copies = append(c.Copies, x)
		}
	}
	return c
}

// What is read by hand is what msgpack reads, and all that a cluster has can be.
func TestFastChunk(t *testing.T) {
	for range 50_000 {
		c := someChunk()
		b := Encode(c)
		want := unpack[Chunk](b)
		got, ok := fastChunk(b)
		if ok && !reflect.DeepEqual(got, want) {
			t.Fatalf("%+v, not %+v", got, want)
		}
		usual := c.Unused >= 0 && len(c.Uses) < 16 && len(c.Copies) < 16
		for _, x := range c.Copies {
			usual = usual && len(x.Disk) < 256
		}
		if usual && !ok {
			t.Fatalf("%+v isn't read by hand", c)
		}
		if x := unpackChunk(b); !reflect.DeepEqual(x, want) {
			t.Fatalf("%+v, not %+v", x, want)
		}
	}
}

// Whatever it is given: it says no, or what msgpack says.
func FuzzFastChunk(f *testing.F) {
	for range 50 {
		f.Add(Encode(someChunk()))
	}
	f.Add(Encode(map[string]any{"s": 1, "other": "x"}))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, ok := fastChunk(b)
		if !ok {
			return
		}
		var want Chunk
		if err := Decode(b, &want); err != nil || !reflect.DeepEqual(got, &want) {
			t.Fatalf("%+v, not %+v, %v", got, want, err)
		}
	})
}

func TestServerClone(t *testing.T) {
	b := Encode(&Server{ID: "a", Machine: "m", Disks: []Disk{{"d", "/p"}}, DrainDisks: []string{"d"}, Tags: []string{"ssd"}, DiskTags: map[string][]string{"d": {"x"}}})
	s := serverOf(b).clone()
	if !reflect.DeepEqual(s, unpack[Server](b)) {
		t.Fatal("it is another", s)
	}
	s.Disks[0].ID, s.DrainDisks[0], s.Tags[0], s.DiskTags["d"][0] = "?", "?", "?", "?"
	s.DiskTags["e"] = nil
	if !reflect.DeepEqual(serverOf(b), unpack[Server](b)) {
		t.Fatal("a change of one changed what is kept")
	}
}

func BenchmarkChunk(b *testing.B) {
	r := Encode(&Chunk{Size: 65536, Uses: []Use{{1, 2, 1700000000}}, Copies: []Copy{{Server: "zion", Disk: "0123456789abcdef"}, {Server: "asgard", Disk: "0123456789abcdef"}}})
	b.Run("fast", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			unpackChunk(r)
		}
	})
	b.Run("msgpack", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			unpack[Chunk](r)
		}
	})
}
