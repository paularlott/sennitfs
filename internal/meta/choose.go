package meta

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/paularlott/sennitfs/internal/chunkstore"
)

// Choose picks n servers on different machines for a chunk, none on those in
// not. Each server has a chance in proportion to its free space, but for one
// chunk the choice is always the same as long as that hardly changes: storing
// it again finds it there.
func Choose(h Hash, l []Taker, n int, not map[string]bool) (out []Address) {
	used := map[string]bool{}
	for _, x := range Ranked(h, l) {
		if len(out) == n {
			break
		}
		if !not[x.Machine] && !used[x.Machine] {
			used[x.Machine] = true
			out = append(out, x.Address)
		}
	}
	return out
}

// Place picks disks for the first n copies of what is wanted that aren't at a
// place in have, and says whether that is all of them. The more a disk has free,
// the likelier it is.
func (w Demand) Place(h Hash, disks []Taker, n int, have []Spot) (out []Address, all bool) {
	l := Ranked(h, disks)
	spots := have[:len(have):len(have)]
	for _, t := range l {
		spots = append(spots, Spot{t.ID, t.Disk, t.Machine, t.Tags})
	}
	f := Demand{Groups: First(w.Groups, n), Spread: w.Spread}.Fit(spots)
	for i := range f.Slots {
		if at := max(f.Right[i], f.Other[i]); at >= len(have) {
			out = append(out, l[at-len(have)].Address)
		}
	}
	return out, f.Missing() == 0
}

// Ranked puts servers or disks in the order to choose them in for a chunk.
func Ranked(h Hash, l []Taker) (out []Taker) {
	type scored struct {
		t     Taker
		score float64
	}
	var s []scored
	for _, t := range l {
		// Space in steps, so that small changes change nothing.
		free := math.Exp2(math.Floor(math.Log2(float64(max(t.Free, 1)))*4) / 4)
		sum := chunkstore.Sum(append(h[:len(h):len(h)], t.ID+t.Disk...))
		u := (float64(binary.BigEndian.Uint64(sum[:])>>11) + 0.5) / (1 << 53)
		s = append(s, scored{t, free / -math.Log(u)})
	}
	slices.SortFunc(s, func(a, b scored) int {
		if a.score > b.score {
			return -1
		}
		return 1
	})
	for _, x := range s {
		out = append(out, x.t)
	}
	return out
}
