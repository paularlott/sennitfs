package meta

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestGroups(t *testing.T) {
	for in, want := range map[string]string{
		"3": "3", " 3  ssd ": "3 ssd", "2 dc=mel+rack=1": "2 dc=mel+rack=1", "3 dc=mel/dc=syd": "3 dc=mel/dc=syd",
		"2 dc=mel,1 dc=syd": "2 dc=mel, 1 dc=syd", "1 a+b/c,8": "1 a+b/c, 8",
		"": "", "0": "", "x": "", "3 ssd hdd": "", "3 ssd+": "", "3 /ssd": "", "10": "", "5 a, 5 b": "", "3,": "", "-1 ssd": "", "2 a*": "",
	} {
		l, err := ParseGroups(in)
		if (err != nil) != (want == "") || err == nil && ShowGroups(l) != want {
			t.Errorf("%q: %q %v", in, ShowGroups(l), err)
		}
	}
	g, _ := ParseGroups("1 a+b/c")
	for tags, want := range map[string]bool{"a": false, "ab": true, "c": true, "b": false, "": false, "xc": true} {
		var l []string
		for _, x := range tags {
			l = append(l, string(x))
		}
		if g[0].Takes(l) != want {
			t.Error(tags, !want)
		}
	}
}

// best tries every way to put copies on spots: the most that can be right, and
// then the most in all, each disk once and each machine once.
func best(slots []Group, spots []Spot) (right, all int) {
	var try func(slot int, machines map[string]bool, r, n int)
	try = func(slot int, machines map[string]bool, r, n int) {
		if slot == len(slots) {
			if r > right || r == right && n > all {
				right, all = r, n
			}
			return
		}
		try(slot+1, machines, r, n)
		for _, s := range spots {
			if machines[s.Machine] {
				continue
			}
			machines[s.Machine] = true
			if slots[slot].Takes(s.Tags) {
				try(slot+1, machines, r+1, n+1)
			} else {
				try(slot+1, machines, r, n+1)
			}
			delete(machines, s.Machine)
		}
	}
	try(0, map[string]bool{}, 0, 0)
	return right, all
}

func TestFit(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	rules := []string{"1", "2", "3", "2 a", "3 a", "2 a, 1 b", "1 a+b, 1 a, 1", "2 a/b, 1 c", "1 c, 2"}
	sharing := 0
	for n := range 20000 {
		groups, _ := ParseGroups(rules[r.IntN(len(rules))])
		var spots []Spot
		for m := range r.IntN(5) {
			for d := range 1 + r.IntN(2) {
				s := Spot{Server: fmt.Sprint("s", m), Disk: fmt.Sprint(m, "-", d), Machine: fmt.Sprint("m", m)}
				for _, x := range []string{"a", "b", "c"} {
					if r.IntN(2) == 0 {
						s.Tags = append(s.Tags, x)
					}
				}
				spots = append(spots, s)
			}
		}
		r.Shuffle(len(spots), func(i, k int) { spots[i], spots[k] = spots[k], spots[i] })
		w := Demand{Groups: groups, Spread: Total(groups)}
		name := fmt.Sprint(n, " ", ShowGroups(groups), " on ", spots)
		check := func(f *Fitted, share int) (machines int) {
			t.Helper()
			disks, by := map[string]bool{}, map[string]int{}
			for i := range f.Slots {
				at := max(f.Right[i], f.Other[i])
				if f.Right[i] >= 0 && (f.Other[i] >= 0 || !f.Slots[i].Takes(spots[at].Tags)) {
					t.Fatal(name, "not right", f)
				}
				if at < 0 {
					continue
				}
				if disks[spots[at].Disk] {
					t.Fatal(name, "two on a disk", f)
				}
				disks[spots[at].Disk] = true
				by[spots[at].Machine]++
			}
			if len(disks)-len(by) > share {
				t.Fatal(name, "too many share a machine", f)
			}
			return len(by)
		}
		f := w.Fit(spots)
		check(f, 0)
		right, all := best(f.Slots, spots)
		if got := len(f.Slots) - f.Missing() - f.Wrong(); got != right || len(f.Slots)-f.Missing() != all {
			t.Fatal(name, "right", got, "of", right, "in all", len(f.Slots)-f.Missing(), "of", all)
		}
		// What spread says can be reached, and no copy shares a machine unless
		// there is no other way.
		var servers []*Server
		for _, s := range spots {
			i := slices.IndexFunc(servers, func(x *Server) bool { return x.ID == s.Server })
			if i < 0 {
				servers = append(servers, &Server{ID: s.Server, Machine: s.Machine, DiskTags: map[string][]string{}})
				i = len(servers) - 1
			}
			servers[i].Disks = append(servers[i].Disks, Disk{ID: s.Disk})
			servers[i].DiskTags[s.Disk] = s.Tags
		}
		if len(servers) == 0 {
			continue
		}
		w.Spread = spread(groups, servers)
		f = w.Fit(spots)
		if m := check(f, Total(groups)-w.Spread); m < w.Spread {
			t.Fatal(name, "on", m, "machines, not", w.Spread)
		} else if m < len(f.Slots)-f.Missing() {
			sharing++
		}
		if w.Spread < min(right, 1) || w.Spread > len(servers) {
			t.Fatal(name, "spread", w.Spread)
		}
		// Copies that are there already are kept if they are of use.
		if f.Missing() == 0 && f.Wrong() == 0 {
			var kept []Spot
			for i := range f.Slots {
				kept = append(kept, spots[f.Right[i]])
			}
			again := w.Fit(append(kept, spots...))
			for i := range again.Slots {
				if again.Right[i] < 0 || again.Right[i] >= len(kept) {
					t.Fatal(name, "moves what is right", again)
				}
			}
		}
	}
	if sharing < 1000 {
		t.Error("only", sharing, "with copies that share a machine")
	}
}
