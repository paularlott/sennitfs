package main

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

func TestFullness(t *testing.T) {
	server := func(id string, free uint64) meta.ServerStatus {
		return meta.ServerStatus{Server: meta.Server{ID: id}, Up: true, DiskStats: []meta.DiskStatus{{ID: id, Total: 100, Free: free, Up: true}}}
	}
	a, b, c := server("a", 92), server("b", 90), server("c", 10)
	c.Draining = true
	for want, l := range map[string][]meta.ServerStatus{
		"": {a, c},
		": disks are 8 to 10% full, other files on them included": {a, b, c},
		": all disks are 8% full":                                 {a, a},
	} {
		if got := fullness(l); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
