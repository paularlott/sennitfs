package master

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

type layout struct {
	disks  []tank
	chunks []simChunk
}

type simChunk struct {
	h    meta.Hash
	size float64
	on   []diskKey
}

// random makes a layout of machines with servers and disks of unequal size,
// filled unevenly, as after adding disks or servers.
func random(r *rand.Rand) (l layout, copies int) {
	copies = 1 + r.IntN(3)
	machines := copies + r.IntN(5)
	for m := range machines {
		for s := range 1 + r.IntN(4)/3 {
			for d := range 1 + r.IntN(3) {
				size := float64(20+r.IntN(200)) * 1e9
				l.disks = append(l.disks, tank{key: diskKey{fmt.Sprintf("m%ds%d", m, s), fmt.Sprint("d", d)},
					machine: fmt.Sprint("m", m), total: size, takes: true})
			}
		}
	}
	// New ones get nothing to begin with.
	empty := map[diskKey]bool{}
	for _, k := range l.disks {
		empty[k.key] = r.IntN(3) == 0
	}
	amount := 0.1 + 0.6*r.Float64()
	var total float64
	for _, k := range l.disks {
		total += k.total
	}
	chunk := total / 3000
	for i := 0; float64(i)*chunk*float64(copies) < total*amount; i++ {
		c := simChunk{size: chunk * (0.1 + 0.9*r.Float64())}
		binary.BigEndian.PutUint64(c.h[:], r.Uint64())
		var machinesUsed []string
		for _, j := range r.Perm(len(l.disks)) {
			k := &l.disks[j]
			if len(c.on) < copies && !empty[k.key] && !slices.Contains(machinesUsed, k.machine) && k.used+c.size < k.total*0.95 {
				k.used += c.size
				c.on = append(c.on, k.key)
				machinesUsed = append(machinesUsed, k.machine)
			}
		}
		if len(c.on) == copies {
			l.chunks = append(l.chunks, c)
		} else {
			for _, x := range c.on {
				l.disks[slices.IndexFunc(l.disks, func(k tank) bool { return k.key == x })].used -= c.size
			}
		}
	}
	return l, copies
}

func potential(p *plan) (s float64) {
	for _, k := range p.tanks {
		s += k.used * k.used / k.total
	}
	return s
}

// even moves chunks as the master does, until nothing moves, and checks each
// move. It returns the bytes moved.
func even(t *testing.T, p *plan, l *layout, copies int, seed string) (moved float64) {
	t.Helper()
	machine := func(k diskKey) string { return p.by[k].machine }
	for pass := 0; p.uneven(p.stop); pass++ {
		if pass > 30 {
			t.Fatal(seed, "doesn't settle")
		}
		n := 0
		for i := range l.chunks {
			c := &l.chunks[i]
			before := potential(p)
			from, to := p.move(c.h, c.size, c.on, nil, nil)
			if from == nil {
				continue
			}
			n++
			moved += c.size
			at := slices.Index(c.on, from.key)
			if at < 0 || slices.Contains(c.on, to.key) {
				t.Fatal(seed, "a move from where there is no copy, or to where there is one")
			}
			c.on[at] = to.key
			seen := map[string]bool{}
			for _, x := range c.on {
				seen[machine(x)] = true
			}
			if len(seen) != copies {
				t.Fatal(seed, "two copies on one machine", c.on)
			}
			if to.used > to.total {
				t.Fatal(seed, "more than fits on a disk")
			}
			if after := potential(p); after >= before {
				t.Fatal(seed, "a move that doesn't even anything out", before, after)
			}
			if !p.uneven(p.stop) {
				break
			}
		}
		if n == 0 {
			break
		}
	}
	return moved
}

func TestPlanSettles(t *testing.T) {
	balanced, stuck := 0, 0
	for seed := range uint64(1500) {
		name := fmt.Sprint("seed ", seed)
		r := rand.New(rand.NewPCG(seed, 1))
		l, copies := random(r)
		p := newPlan(slices.Clone(l.disks), 0.05)
		before, excess := mean(p.tanks), p.excess()
		uneven := p.uneven(p.start)
		moved := even(t, p, &l, copies, name)
		// Each move is from above the average to below it, so little more moves
		// than was above it: some goes on through a disk to another.
		biggest := 0.0
		for _, c := range l.chunks {
			biggest = max(biggest, c.size)
		}
		if limit := excess*1.15 + biggest*float64(len(p.tanks)); moved > limit {
			t.Errorf("%s: moved %.0f GB with %.0f GB above the average", name, moved/1e9, excess/1e9)
		}
		if d := mean(p.tanks) - before; d > 1e-9 || d < -1e-9 {
			t.Fatal(name, "bytes came or went")
		}
		// Nothing moves a second time.
		if again := even(t, p, &l, copies, name); again > 0 && !p.uneven(p.stop) {
			t.Fatal(name, "moved again")
		}
		if !uneven {
			continue
		}
		if p.uneven(p.start) {
			stuck++
		} else {
			balanced++
		}
		// With a copy each and two machines or more, nothing stands in the way.
		if copies == 1 && len(l.disks) > 1 && p.uneven(p.start) {
			t.Error(name, "stays uneven", describe(p))
		}
	}
	t.Logf("%d evened out, %d as far as the machines allow", balanced, stuck)
	if balanced < 500 {
		t.Error("too few layouts were evened out")
	}
}

func describe(p *plan) (s string) {
	for _, k := range p.tanks {
		s += fmt.Sprintf(" %s/%s %.0fGB %.0f%%", k.key.server, k.key.disk, k.total/1e9, 100*k.full())
	}
	return s
}

func disks(of ...[3]any) (l []tank) {
	for _, x := range of {
		machine, total, used := x[0].(string), float64(x[1].(int))*1e9, float64(x[2].(int))*1e9
		l = append(l, tank{key: diskKey{machine, fmt.Sprint(len(l))}, machine: machine, total: total, used: used, takes: true})
	}
	return l
}

func TestPlanFewMachines(t *testing.T) {
	h := meta.Hash{1}
	// Three machines and three copies: nothing can move between them.
	p := newPlan(disks([3]any{"a", 100, 60}, [3]any{"b", 200, 60}, [3]any{"c", 400, 60}), 0.05)
	if from, to := p.move(h, 1e9, []diskKey{{"a", "0"}, {"b", "1"}, {"c", "2"}}, nil, nil); from != nil {
		t.Error("moved", from.key, to.key)
	}
	// Two big and one small, two copies: the small one gives to a big one only
	// where that has none.
	p = newPlan(disks([3]any{"a", 1000, 100}, [3]any{"b", 1000, 100}, [3]any{"c", 100, 80}), 0.05)
	on := []diskKey{{"a", "0"}, {"c", "2"}}
	from, to := p.move(h, 1e9, on, nil, nil)
	if from == nil || from.key.server != "c" || to.key.server != "b" {
		t.Error("not from the small one to the big one without", from, to)
	}
	// A disk too full to take anything is given nothing.
	p = newPlan(disks([3]any{"a", 100, 99}, [3]any{"b", 1, 0}), 0.05)
	p.by[diskKey{"b", "1"}].total = margin
	if from, _ := p.move(h, 1e9, []diskKey{{"a", "0"}}, nil, nil); from != nil {
		t.Error("moved to a full disk")
	}
	// Between disks of one machine.
	p = newPlan(disks([3]any{"a", 100, 80}, [3]any{"a", 100, 0}), 0.05)
	if _, to := p.move(h, 1e9, []diskKey{{"a", "0"}}, nil, nil); to == nil || to.key.disk != "1" {
		t.Error("not to the new disk of the machine")
	}
	// A move that would only put the other disk ahead isn't made: it would go
	// back and forth.
	p = newPlan(disks([3]any{"a", 100, 70}, [3]any{"b", 100, 40}), 0.05)
	if from, to := p.move(h, 40e9, []diskKey{{"a", "0"}}, nil, nil); from != nil {
		t.Error("moved, leaving them the other way round", from, to)
	}
	// A disk being drained goes to the emptiest that may, however even all is,
	// and nowhere if none may.
	p = newPlan(disks([3]any{"a", 100, 50}, [3]any{"a", 100, 50}, [3]any{"b", 100, 50}), 0.05)
	drain := diskKey{"a", "0"}
	p.by[drain].takes = false
	if from, to := p.move(h, 1e9, []diskKey{drain, {"b", "2"}}, &drain, nil); from == nil || to.key != (diskKey{"a", "1"}) {
		t.Error("a drained copy didn't go to the other disk", from, to)
	}
	if from, _ := p.move(h, 1e9, []diskKey{drain, {"a", "1"}, {"b", "2"}}, &drain, nil); from != nil {
		t.Error("a drained copy went to a machine that has one")
	}
}
