package master

import (
	"fmt"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
)

// room is how much there is on the disks of the masters.
func (m *Master) room() mlog.Room {
	if m.node == nil {
		return mlog.Enough // it isn't running yet
	}
	return m.node.Room()
}

// machines are those with a disk that new copies may go to, and with room only
// those of them where there is some.
func (p *place) machines(room bool) (l []string) {
	for _, s := range p.servers {
		if s.where == up && !s.Draining && (!room || s.free >= margin) && !slices.Contains(l, s.Machine) {
			l = append(l, s.Machine)
		}
	}
	return l
}

// space says what doesn't work, or soon won't, as disks are full.
func (t *term) space(p *place, s *meta.Status) (x meta.Space, err error) {
	var full []string
	if t.m.room() == mlog.None {
		full = append(full, "the disks of the masters are full")
	}
	room, all := len(p.machines(true)), len(p.machines(false))
	most := 0 // copies
	if err := t.view(func(v *meta.View) error {
		var short []string
		l := v.Buckets()
		for _, b := range l {
			most = max(most, b.Copies)
			// Those with places of their own are found out about when they are used.
			if n := b.Writes(); room < n && n <= all && v.WantOf(b).Plain() {
				short = append(short, b.Name)
			}
		}
		if len(short) > 0 {
			which := "any bucket"
			if len(short) < len(l) {
				which = strings.Join(short[:min(len(short), 5)], ", ")
				if len(short) > 5 {
					which += fmt.Sprintf(" and %d more", len(short)-5)
				}
			}
			full = append(full, fmt.Sprintf("only %d of %d machines with chunk servers have room, too few for %s", room, all, which))
		}
		return nil
	}); err != nil {
		return x, err
	}
	x.Full = strings.Join(full, ", and ")
	waiting := s.Repair.Under > 0 || slices.ContainsFunc(s.Balance.Drains, func(d meta.Drain) bool { return d.Known && d.Left > 0 && !d.Copied })
	if waiting && room < min(most, all) {
		x.Waits = fmt.Sprintf("%d of %d machines with chunk servers have room, and a chunk has up to %d copies, each on another", room, all, most)
	}
	for _, m := range s.Masters {
		if m.Reachable && m.Disk > int(mlog.Enough) {
			x.Filling = append(x.Filling, "the disk of master "+m.ID)
		}
	}
	for _, v := range s.Servers {
		for _, d := range v.DiskStats {
			if v.Up && d.Up && low(d.Free, d.Total) {
				x.Filling = append(x.Filling, fmt.Sprintf("%s on chunk server %s has %d MiB left for chunks, of %d", d.Path, v.ID, d.Free>>20, d.Total>>20))
			}
		}
	}
	return x, nil
}
