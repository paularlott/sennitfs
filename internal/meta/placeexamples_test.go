package meta

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/chunkstore"
)

// The examples of docs/placement.md. Change both together.
func TestPlacementExamples(t *testing.T) {
	const ssds, hdds = "node1/ssd node2/ssd node3/ssd ", "node1/hdd:8 node2/hdd:8 "
	const racks = "node1/a@rack=a node2/a@rack=a node3/a@rack=b node4/a@rack=b"
	const sites = "mel1/a@dc=mel mel2/a@dc=mel mel3/a@dc=mel syd1/a@dc=syd syd2/a@dc=syd"
	for _, x := range []struct {
		name, disks, rule string
		writes            int
		off               string // full or down
		want              string // all places that come up, and some with their share
	}{
		{"1", "node1/a node2/a node3/a", "2", 2, "", "node1+node2=33 node1+node3=33 node2+node3=33"},
		{"2", "node1/a:4 node2/a:4 node3/a:1", "2", 2, "", "node1+node2=71 node1+node3=14 node2+node3=14"},
		{"four disks or one", "node1/a node1/b node1/c node1/d node2/a node3/a", "2", 2, "", "node1+node2=33 node1+node3=33 node2+node3=33"},
		{"3 ssd", ssds + hdds, "2 ssd", 2, "", "node1/ssd+node2/ssd=33 node1/ssd+node3/ssd=33 node2/ssd+node3/ssd=33"},
		{"3 hdd", ssds + hdds, "2 hdd", 2, "", "node1/hdd+node2/hdd"},
		{"3 both", ssds + hdds, "1 ssd, 1 hdd", 2, "", "node1/hdd+node2/ssd node1/hdd+node3/ssd node1/ssd+node2/hdd node2/hdd+node3/ssd"},
		{"3 any", ssds + hdds, "2", 2, "", "node1+node2=83 node1+node3=8 node2+node3=8"},
		{"4 another machine", ssds + hdds, "3 hdd", 3, "", "node1/hdd+node2/hdd+node3/ssd"},
		{"4 more disks", "node1/hdd node1/hdd2 node2/hdd node2/hdd2 node3/ssd", "3 hdd", 3, "",
			"node1/hdd+node1/hdd2+node2/hdd node1/hdd+node1/hdd2+node2/hdd2 node1/hdd+node2/hdd+node2/hdd2 node1/hdd2+node2/hdd+node2/hdd2"},
		{"4 one machine", "node1/a node1/b", "2", 2, "", "node1/a+node1/b"},
		{"5 one full", ssds + hdds, "2 ssd", 2, "node1/ssd", "node2/ssd+node3/ssd"},
		{"5 two full", ssds + hdds, "2 ssd", 2, "node1/ssd node2/ssd", "node1/hdd+node3/ssd=50 node2/hdd+node3/ssd=50"},
		{"6 any", racks, "2", 2, "", "node1+node2=17 node1+node3=17 node1+node4=17 node2+node3=17 node2+node4=17 node3+node4=17"},
		{"6 either", racks, "2 rack=a/rack=b", 2, "", "node1/a+node2/a=17 node1/a+node3/a=17 node1/a+node4/a=17 node2/a+node3/a=17 node2/a+node4/a=17 node3/a+node4/a=17"},
		{"6 each", racks, "1 rack=a, 1 rack=b", 2, "", "node1/a+node3/a=25 node1/a+node4/a=25 node2/a+node3/a=25 node2/a+node4/a=25"},
		{"6 down", racks, "1 rack=a, 1 rack=b", 2, "node3/a node4/a", "node1/a+node2/a"},
		{"7 write", sites, "2 dc=mel, 1 dc=syd", 2, "", "mel1/a+mel2/a mel1/a+mel3/a mel2/a+mel3/a"},
		{"8 three, 2 copies", "node1/a node2/a node3/a", "2", 2, "node3/a", "node1+node2"},
		{"8 three, 3 copies", "node1/a node2/a node3/a", "3", 2, "node3/a", "node1+node2"},
		{"8 all three", "node1/a node2/a node3/a", "3", 3, "node3/a", "none"},
		{"8 two", "node1/a node2/a", "2", 2, "node2/a", "none"},
	} {
		groups, err := ParseGroups(x.rule)
		if err != nil {
			t.Fatal(err)
		}
		var servers []*Server
		var disks, whole []Taker // whole: servers by their emptiest disk, as the masters give them
		for _, f := range strings.Fields(x.disks) {
			f, tag, _ := strings.Cut(f, "@")
			f, size, _ := strings.Cut(f, ":")
			name, disk, _ := strings.Cut(f, "/")
			free := uint64(1)
			fmt.Sscan(size, &free)
			i := slices.IndexFunc(servers, func(s *Server) bool { return s.ID == name })
			if i < 0 {
				i = len(servers)
				servers = append(servers, &Server{ID: name, Machine: name, Tags: strings.Fields(tag), DiskTags: map[string][]string{}})
			}
			s := servers[i]
			s.Disks, s.DiskTags[disk] = append(s.Disks, Disk{ID: disk}), []string{strings.TrimRight(disk, "2")}
			if slices.Contains(strings.Fields(x.off), f) {
				continue
			}
			d := Taker{Address: Address{ID: name, Disk: disk}, Machine: name, Free: free << 40, Tags: s.TagsOf(disk)}
			disks = append(disks, d)
			d.Disk = ""
			if i := slices.IndexFunc(whole, func(t Taker) bool { return t.ID == name }); i < 0 {
				whole = append(whole, d)
			} else if d.Free > whole[i].Free {
				whole[i] = d
			}
		}
		d := Demand{Groups: groups, Spread: spread(groups, servers)}
		const chunks = 10000
		got := map[string]int{}
		for i := range chunks {
			h := chunkstore.Sum(fmt.Append(nil, x.name, i))
			var l []Address
			if d.Plain() {
				l = Choose(h, whole, x.writes, nil)
			} else {
				l, _ = d.Place(h, disks, x.writes, nil)
			}
			var at []string
			for _, a := range l {
				at = append(at, strings.TrimSuffix(a.ID+"/"+a.Disk, "/"))
			}
			slices.Sort(at)
			if len(at) < x.writes {
				at = []string{"none"}
			}
			got[strings.Join(at, "+")]++
		}
		want := map[string]bool{}
		for _, f := range strings.Fields(x.want) {

			at, share, has := strings.Cut(f, "=")
			want[at] = true
			var percent float64
			if fmt.Sscan(share, &percent); has && max(percent-100*float64(got[at])/chunks, 100*float64(got[at])/chunks-percent) > 2 {
				t.Errorf("%s: %s has %d of %d chunks, not %s%%", x.name, at, got[at], chunks, share)
			}
		}
		if !maps.EqualFunc(got, want, func(n int, _ bool) bool { return n > 0 }) {
			t.Errorf("%s: %v, not %s", x.name, got, x.want)
		}
	}
}
