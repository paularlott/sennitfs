package alert

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

func TestFull(t *testing.T) {
	kinds := func(st *meta.Status) map[string]string {
		m := map[string]string{}
		for _, f := range Check(st, nil, Limits{}, 1, 0).Found {
			m[f.Key] = f.Level
		}
		return m
	}
	st := &meta.Status{}
	st.Masters = []meta.MasterStatus{{ID: "a", Mode: "active", Reachable: true}, {ID: "b", Mode: "following", Reachable: true, Disk: 1}, {ID: "c", Mode: "following", Reachable: true, Disk: 2}}
	m := kinds(st)
	if len(m) != 2 || m["masterfull/b"] != meta.AlertWarn || m["masterfull/c"] != meta.AlertBad {
		t.Error(m)
	}
	st.Space.Full = "only 1 of 3 machines with chunk servers have room"
	if m := kinds(st); m["full/"] != meta.AlertBad {
		t.Error(m)
	}
	// One that can't be reached says nothing about its disk.
	st.Masters[2].Reachable = false
	if l := Check(st, nil, Limits{}, 1, 0); !l.unknown("masterfull/c") || l.unknown("masterfull/b") {
		t.Error(l.Unknown)
	}
}
