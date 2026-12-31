package master

import (
	"slices"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Whether a copy may go somewhere, and how good a place is. Writing, repair,
// removing copies too many and evening out the disks all ask here, so that
// rules about where copies belong, as by tags, have one place to go.

// margin is the free space below which a disk is given nothing.
const margin = 64 << 20

// mayTake says whether a disk may be given new copies at all.
func (s *server) mayTake(disk string) bool {
	return s.where == up && !s.Draining && !slices.Contains(s.DrainDisks, disk)
}

// mayHold says whether a copy of a chunk may go to a disk, given the machines
// that have one that stays: never two on one machine.
func (k *tank) mayHold(size float64, machines []string) bool {
	return k.takes && !k.shut && k.total-k.used-size >= margin && !slices.Contains(machines, k.machine)
}

// fill is how full a disk is, from 0 to 1.
func fill(total, used float64) float64 {
	if total <= 0 {
		return 1
	}
	return min(max(used/total, 0), 1)
}

// crowding says how good the place of a copy that is there is: the higher, the
// sooner it goes when there is one too many.
func (s *server) crowding(c meta.Copy) float64 {
	if s.leaving(c.Disk) {
		return 2
	}
	d := s.disks[c.Disk]
	return fill(float64(d.Total), float64(d.Total)-float64(d.Free))
}

// leaving says whether what is on a disk is to move elsewhere.
func (s *server) leaving(disk string) bool {
	return s.Draining || slices.Contains(s.DrainDisks, disk)
}
