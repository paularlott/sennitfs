package client

import "testing"

// A chunk that is kept must not keep a much larger buffer in memory.
func TestUncopied(t *testing.T) {
	const cs = 1 << 10
	for _, x := range []struct {
		off, size, room int
		want            int // pieces that aren't copied
	}{{0, cs, cs, 1}, {0, cs, 2 * cs, 1}, {0, cs, 3 * cs, 0}, {cs, 2 * cs, 2 * cs, 2}, {0, 16 * cs, 16 * cs, 0}, {0, 16*cs + 5, 17 * cs, 0}, {5, cs, cs, 0}} {
		n := 0
		for _, l := range split([]Span{{Off: int64(x.off), Data: make([]byte, x.size, x.room)}}, cs) {
			if b := uncopied(l, cs); b != nil {
				n++
			}
		}
		if n != x.want {
			t.Errorf("%d bytes at %d in a buffer of %d: %d pieces aren't copied, not %d", x.size, x.off, x.room, n, x.want)
		}
	}
}
