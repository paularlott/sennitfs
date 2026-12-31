package chunkstore

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/klauspost/compress/s2"
)

// What can't be compressed gets larger with every segment. A chunk a little over
// some whole ones once was more than there was room for, which ended the process.
func TestPackSizes(t *testing.T) {
	noise := make([]byte, MaxSize)
	rand.NewChaCha8([32]byte{1}).Read(noise)
	try := func(n, room int) {
		t.Helper()
		b := packSegments(make([]byte, room), noise[:n])
		if got, err := Unpack(b); err != nil || !bytes.Equal(got, noise[:n]) {
			t.Fatalf("%d bytes with room for %d don't come back: %v", n, room, err)
		}
		if len(b) > packedMost(n) {
			t.Fatalf("%d bytes became %d, more than the %d there is room for", n, len(b), packedMost(n))
		}
	}
	for k := 1; k*segment <= MaxSize; k = k*5/4 + 1 {
		step := 1
		if k > 16 {
			step = 13
		}
		for more := 0; more <= 3*k+5 && k*segment+more <= MaxSize; more += step {
			n := k*segment + more
			try(n, s2.MaxEncodedLen(n)) // as it was
			try(n, packedMost(n))
		}
	}
	for _, room := range []int{0, 1, 100, segment, 3 * segment} { // it finds room by itself
		try(5*segment+3, room)
	}
	try(MaxSize, 0)
	packBufs.Put(new([]byte))
	for _, n := range []int{32_769, 65_539, 1 << 20, MaxSize - 1} {
		if Pack(noise[:n]) != nil {
			t.Errorf("%d bytes of noise got smaller", n)
		}
	}
}
