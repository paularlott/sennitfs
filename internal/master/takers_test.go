package master

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

// A server's share follows all its disks that may be given chunks, and only those.
func TestTakers(t *testing.T) {
	gb := func(n uint64) meta.DiskStatus { return meta.DiskStatus{Free: n << 30, Total: 100 << 30} }
	add := func(p *place, id string, draining bool, drain []string, disks map[string]meta.DiskStatus) {
		p.servers[id] = &server{Server: meta.Server{ID: id, Machine: id, Draining: draining, DrainDisks: drain}, disks: disks}
	}
	p := &place{servers: map[string]*server{}, least: margin}
	add(p, "four", false, nil, map[string]meta.DiskStatus{"a": gb(10), "b": gb(20), "c": gb(30), "d": gb(40)})
	add(p, "one", false, nil, map[string]meta.DiskStatus{"a": gb(10)})
	add(p, "drains a disk", false, []string{"b"}, map[string]meta.DiskStatus{"a": gb(10), "b": gb(90)})
	add(p, "has a full disk", false, nil, map[string]meta.DiskStatus{"a": gb(10), "b": {Free: margin - 1, Total: 100 << 30}})
	add(p, "full", false, nil, map[string]meta.DiskStatus{"a": {Free: margin - 1, Total: 100 << 30}, "b": {Free: margin - 1, Total: 100 << 30}})
	add(p, "drained", true, nil, map[string]meta.DiskStatus{"a": gb(50)})
	add(p, "away", false, nil, map[string]meta.DiskStatus{"a": gb(50)})
	p.servers["away"].where = away
	want := map[string]uint64{"four": 100, "one": 10, "drains a disk": 10, "has a full disk": 10}
	l := p.takers()
	for _, x := range l {
		if x.Free>>30 != want[x.ID] {
			t.Errorf("%s with %d GB, not %d", x.ID, x.Free>>30, want[x.ID])
		}
	}
	if len(l) != len(want) {
		t.Errorf("%d servers, not %d: %v", len(l), len(want), l)
	}
}
