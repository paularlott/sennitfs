package meta

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/paularlott/sennit/internal/chunkstore"
)

// Choose picks n servers on different machines for a chunk, none on those in
// not. Each server has a chance in proportion to its free space, but for one
// chunk the choice is always the same as long as that hardly changes: storing
// it again finds it there.
func Choose(h Hash, l []Taker, n int, not map[string]bool) (out []Address) {
	type scored struct {
		t     Taker
		score float64
	}
	var s []scored
	for _, t := range l {
		if !not[t.Machine] {
			// Space in steps, so that small changes change nothing.
			free := math.Exp2(math.Floor(math.Log2(float64(max(t.Free, 1)))*4) / 4)
			sum := chunkstore.Sum(append(h[:len(h):len(h)], t.ID...))
			u := (float64(binary.BigEndian.Uint64(sum[:])>>11) + 0.5) / (1 << 53)
			s = append(s, scored{t, free / -math.Log(u)})
		}
	}
	slices.SortFunc(s, func(a, b scored) int {
		if a.score > b.score {
			return -1
		}
		return 1
	})
	used := map[string]bool{}
	for _, x := range s {
		if len(out) == n {
			break
		}
		if !used[x.t.Machine] {
			used[x.t.Machine] = true
			out = append(out, x.t.Address)
		}
	}
	return out
}
