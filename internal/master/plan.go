package master

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

// The planner decides which copy moves where. It knows disks only as sizes and
// how full they will be once all that is under way is done, so that nothing is
// moved twice because it still looks to be where it was.
//
// A copy moves only if the disk it goes to is not fuller after than the one it
// left. Each such move makes the sum over all disks of used²/size smaller, so
// however stale the numbers, moving comes to an end.

// tank is a disk as the planner sees it.
type tank struct {
	key     diskKey
	machine string
	total   float64
	used    float64 // as it will be
	other   float64 // of that, what isn't chunks and can't be moved
	takes   bool    // may hold copies: it counts for the average
	shut    bool    // but is given none just now, as a copy couldn't be made on it
}

func (k *tank) full() float64 { return fill(k.total, k.used) }

type plan struct {
	tanks []*tank // in a fixed order
	by    map[diskKey]*tank
	// Evening out begins when a disk is start from the average fill, and goes
	// on until none is stop from it.
	start, stop float64
	// pools are the disks that some bucket's copies are kept even on; all, if
	// there are none.
	pools [][]*tank
}

func newPlan(l []tank, start float64) *plan {
	p := &plan{by: map[diskKey]*tank{}, start: start, stop: start * 0.4}
	slices.SortFunc(l, func(a, b tank) int {
		return cmp.Or(cmp.Compare(a.key.server, b.key.server), cmp.Compare(a.key.disk, b.key.disk))
	})
	for _, x := range l {
		p.tanks = append(p.tanks, &x)
		p.by[x.key] = &x
	}
	return p
}

// pooled limits evening out to disks that copies of some bucket can be anywhere
// on.
func (p *plan) pooled(l [][]diskKey) {
	for _, keys := range l {
		var pool []*tank
		for _, k := range p.tanks {
			if slices.Contains(keys, k.key) {
				pool = append(pool, k)
			}
		}
		p.pools = append(p.pools, pool)
	}
}

func (p *plan) all() [][]*tank {
	if len(p.pools) == 0 {
		return [][]*tank{p.tanks}
	}
	return p.pools
}

// mean is how full those of the disks that may hold copies are together.
func mean(l []*tank) float64 {
	var total, used float64
	for _, k := range l {
		if k.takes {
			total, used = total+k.total, used+min(max(k.used, 0), k.total)
		}
	}
	return fill(total, used)
}

// uneven says whether a disk is further than by from the average.
func (p *plan) uneven(by float64) bool {
	return slices.ContainsFunc(p.all(), func(l []*tank) bool {
		m := mean(l)
		return slices.ContainsFunc(l, func(k *tank) bool { return k.takes && (k.full() > m+by || k.full() < m-by) })
	})
}

// describe says how full each disk is, for the log.
func (p *plan) describe() string {
	var l []string
	for _, k := range p.tanks {
		s := fmt.Sprintf("%s:%.0f%%", k.key.server, 100*k.full())
		if !k.takes || k.shut {
			s += " (not to)"
		}
		l = append(l, s)
	}
	return strings.Join(l, " ")
}

// excess is the bytes of chunks on disks above the average: about what is left to
// move.
func (p *plan) excess() (most float64) {
	for _, l := range p.all() {
		n, m := 0.0, mean(l)
		for _, k := range l {
			if k.takes && k.full() > m {
				n += max(min(k.used-m*k.total, k.used-k.other), 0)
			}
		}
		most = max(most, n)
	}
	return most
}

// move picks a move for a chunk with copies on the disks in on, if one would
// help, and counts it as done. With drain set, the copy there is to leave its
// disk, however full the others are. may, if given, says where a copy can go
// instead of where it is; without it, that is any machine that has none.
func (p *plan) move(h meta.Hash, size float64, on []diskKey, drain *diskKey, may func(from, to diskKey) bool) (from, to *tank) {
	var froms []*tank
	if drain != nil {
		if k := p.by[*drain]; k != nil {
			froms = []*tank{k}
		}
	} else {
		for _, x := range on {
			if k := p.by[x]; k != nil && k.takes {
				froms = append(froms, k)
			}
		}
		slices.SortStableFunc(froms, func(a, b *tank) int { return cmp.Compare(b.full(), a.full()) })
	}
	m := mean(p.tanks)
	for _, from = range froms {
		tanks := p.tanks
		if may != nil {
			tanks = slices.DeleteFunc(slices.Clone(p.tanks), func(k *tank) bool { return k != from && !may(from.key, k.key) })
			m = mean(tanks)
		}
		var machines []string
		for _, x := range on {
			if k := p.by[x]; may == nil && k != nil && x != from.key {
				machines = append(machines, k.machine)
			}
		}
		var best *tank
		var tie uint64
		for _, k := range tanks {
			if k == from || !k.mayHold(size, machines) {
				continue
			}
			after := fill(k.total, k.used+size)
			if drain == nil {
				if fill(from.total, from.used-size) < after {
					continue
				}
				if f := from.full(); !(f > m+p.stop && k.full() < m || k.full() < m-p.stop && f > m) {
					continue
				}
			}
			// Equally full ones take turns.
			sum := chunkstore.Sum(append(h[:len(h):len(h)], k.key.server+k.key.disk...))
			t := binary.BigEndian.Uint64(sum[:])
			if best == nil || k.full() < best.full() || k.full() == best.full() && t < tie {
				best, tie = k, t
			}
		}
		if best != nil {
			from.used -= size
			best.used += size
			return from, best
		}
	}
	return nil, nil
}
