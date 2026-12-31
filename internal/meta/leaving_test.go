package meta

import (
	"fmt"
	"maps"
	"testing"
)

// How much is condemned on each disk is right after copies were condemned,
// condemned once more, deleted, reported as deleted twice, and after their server
// is gone.
func TestLeaving(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := &held{T: t, s: s}
	h.must(0, "init", &Init{ChunkSize: 1 << 20, Timing: Timing{Ticket: 1 << 40, Unused: 1, Session: 1 << 40, Removed: 1, Build: 1 << 40}}, nil)
	for _, id := range []string{"s1", "s2"} {
		h.must(0, "server-put", &PutServer{Server: Server{ID: id, Machine: id, Addr: id, Disks: []Disk{{ID: "a"}, {ID: "b"}}}}, nil)
	}
	h.must(0, "bucket-create", &CreateBucket{Name: "files", Copies: 2}, nil)
	stamp := byte(0)
	var copies []Receipt
	put := func(n byte, disk string) {
		var l []Receipt
		for _, id := range []string{"s1", "s2"} {
			stamp++
			l = append(l, Receipt{Hash: Hash{n}, Copy: Copy{Server: id, Disk: disk, Stamp: Stamp{stamp}}})
		}
		copies = append(copies, l...)
		h.must(0, "put-object", &PutObject{Bucket: "files", Path: fmt.Sprint(n, stamp), Pieces: []Piece{{Hash: Hash{n}, Size: uint32(n) * 10}}, Size: uint64(n) * 10, Receipts: l, Ticket: 1 << 30}, nil)
	}
	want := func(server string, l map[string]uint64) {
		t.Helper()
		s.View(func(v *View) error {
			if got := v.Leaving(server); !maps.Equal(got, l) {
				t.Errorf("%s has %v, not %v", server, got, l)
			}
			for _, p := range v.Check() {
				t.Error(p)
			}
			return nil
		})
	}
	put(1, "a")
	put(2, "b")
	want("s1", map[string]uint64{})
	put(1, "b") // instead of those on a
	put(2, "b")
	want("s1", map[string]uint64{"a": 10, "b": 20})
	put(2, "a")
	want("s2", map[string]uint64{"a": 10, "b": 40})
	h.must(0, "condemn-leftovers", &CondemnLeftovers{Copies: copies[:2]}, nil)
	want("s1", map[string]uint64{"a": 10, "b": 40})
	h.must(0, "deleted", &Deleted{Copies: copies[:4]}, nil)
	h.must(0, "deleted", &Deleted{Copies: copies[:4]}, nil)
	want("s1", map[string]uint64{"b": 20})
	want("s2", map[string]uint64{"b": 20})
	h.must(0, "server-put", &PutServer{Server: Server{ID: "s3", Machine: "s3", Addr: "s3"}}, nil)
	var lose []Receipt
	s.View(func(v *View) error {
		for _, c := range v.Chunks(nil, 100) {
			for _, x := range c.Copies {
				if x.Server == "s2" {
					lose = append(lose, Receipt{Hash: c.Hash, Copy: x})
				}
			}
		}
		return nil
	})
	h.must(0, "copies-lose", &LoseCopies{Copies: lose}, nil)
	h.must(0, "server-forget", &ForgetServer{ID: "s2"}, nil)
	want("s2", map[string]uint64{})
	want("s1", map[string]uint64{"b": 20})
}
