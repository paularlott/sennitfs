package main

import (
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

func TestVerdict(t *testing.T) {
	bad := meta.Alert{Key: "server/a", Level: meta.AlertBad, Text: "Chunk server a\nis | down."}
	warn := meta.Alert{Key: "quota/b", Level: meta.AlertWarn, Text: "Bucket b is nearly full.", Raised: 1}
	ending := bad
	ending.Ending = true
	st := func(l ...meta.Alert) *meta.Status {
		return &meta.Status{AlertsAt: 1, Alerts: l, Masters: []meta.MasterStatus{{ID: "m1", Reachable: true}, {ID: "m2"}},
			Servers: []meta.ServerStatus{{Up: true, DiskStats: []meta.DiskStatus{{Total: 200, Free: 50, Up: true}}}}, Repair: meta.RepairStatus{Scanned: 7, Under: 2}}
	}
	const figures = " | masters_up=1;;;0;2 servers_up=1;;;0;1 chunks_under=2 chunks_lost=0 used=75.0%"
	early := st() // the master hasn't looked yet, so what can be seen is judged here
	early.AlertsAt = 0
	for _, x := range []struct {
		s    *meta.Status
		code int
		want string
	}{
		{st(), checkOK, "1 masters and 1 chunk servers are up, 7 chunks, disks 75% full"},
		{st(ending), checkOK, "1 masters and"},
		{st(warn), checkWarning, "Bucket b is nearly full."},
		{st(warn, bad), checkCritical, "Chunk server a is / down. Bucket b is nearly full."},
		{st(warn, warn, warn, warn, warn, warn, bad), checkCritical, "And 2 more."},
		{early, checkCritical, "Master m2 can't be reached."},
	} {
		code, line := verdict(x.s)
		text, after, _ := strings.Cut(line, " | ")
		if code != x.code || !strings.Contains(text, x.want) || " | "+after != figures || strings.Contains(line, "\n") {
			t.Errorf("%d %q, not %d %q", code, line, x.code, x.want)
		}
	}
}
