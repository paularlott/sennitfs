package meta

import (
	"slices"
	"testing"
)

func TestUserIDs(t *testing.T) {
	var many []uint32
	for n := range uint32(MaxGroups + 1) {
		many = append(many, n+1)
	}
	for _, c := range []struct {
		uid  uint32
		gids []uint32
		ok   bool
		want []uint32
	}{
		{0, nil, true, nil},
		{0, []uint32{0}, true, nil},
		{0, []uint32{5}, false, nil},
		{5, nil, false, nil},
		{5, []uint32{5, 6, 5}, true, []uint32{5, 6}},
		{5, []uint32{0}, true, []uint32{0}},
		{5, many[1:], true, many[1:]},
		{5, many, false, nil},
		{1<<32 - 1, []uint32{5}, false, nil},
	} {
		u := &User{UID: c.uid, GIDs: c.gids}
		if err := u.ids(); (err == nil) != c.ok || c.ok && !slices.Equal(u.GIDs, c.want) {
			t.Errorf("%d %v: %v %v", c.uid, c.gids, u.GIDs, err)
		}
	}
}
