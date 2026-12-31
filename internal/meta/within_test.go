package meta

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// Of many folders in each other each is looked at once. A folder 1,500 deep kept
// the master busy for minutes, as it went all the way up from each of them.
func TestWithin(t *testing.T) {
	x := newSnapState(t)
	parent := map[uint64]uint64{}
	add := func(in uint64, name string) uint64 {
		var i Inode
		x.must("make", &Make{Parent: in, Name: name, Kind: Dir, Mode: 0755}, &i)
		parent[i.Ino] = in
		return i.Ino
	}
	dirs := []uint64{x.b.Root}
	for n := range 300 {
		dirs = append(dirs, add(dirs[rand.IntN(len(dirs))], "d"+string(rune('0'+n%10))+string(rune('a'+n/10))))
	}
	x.view(func(v *View) {
		for _, in := range append(dirs, 0, 1<<40) {
			var want []uint64
			for _, d := range dirs {
				for u := d; u != 0; u = parent[u] {
					if u == in {
						want = append(want, d)
						break
					}
				}
			}
			if got := v.Within(in, dirs); !slices.Equal(got, want) {
				t.Fatalf("in %d: %v, want %v", in, got, want)
			}
		}
	})
	other := add(x.b.Root, "other")
	deep := []uint64{x.b.Root}
	for range 3000 {
		deep = append(deep, add(deep[len(deep)-1], "deep"))
	}
	slices.Reverse(deep)
	x.view(func(v *View) {
		s := time.Now()
		if l := v.Within(other, deep); len(l) != 0 {
			t.Error(l)
		}
		if took := time.Since(s); took > 2*time.Second {
			t.Errorf("took %s", took)
		}
	})
}
