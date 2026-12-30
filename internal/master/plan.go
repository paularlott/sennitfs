package master

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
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

// mean is how full the disks that may hold copies are together.
func (p *plan) mean() float64 {
	var total, used float64
	for _, k := range p.tanks {
		if k.takes {
			total, used = total+k.total, used+min(max(k.used, 0), k.total)
		}
	}
	return fill(total, used)
}

// uneven says whether a disk is further than by from the average.
func (p *plan) uneven(by float64) bool {
	m := p.mean()
	return slices.ContainsFunc(p.tanks, func(k *tank) bool { return k.takes && (k.full() > m+by || k.full() < m-by) })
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

// excess is the bytes on disks above the average: about what is left to move.
func (p *plan) excess() (n float64) {
	m := p.mean()
	for _, k := range p.tanks {
		if k.takes && k.full() > m {
			n += k.used - m*k.total
		}
	}
	return n
}

// move picks a move for a chunk with copies on the disks in on, if one would
// help, and counts it as done. With drain set, the copy there is to leave its
// disk, however full the others are.
func (p *plan) move(h meta.Hash, size float64, on []diskKey, drain *diskKey) (from, to *tank) {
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
	m := p.mean()
	for _, from = range froms {
		var machines []string
		for _, x := range on {
			if k := p.by[x]; k != nil && x != from.key {
				machines = append(machines, k.machine)
			}
		}
		var best *tank
		var tie uint64
		for _, k := range p.tanks {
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
