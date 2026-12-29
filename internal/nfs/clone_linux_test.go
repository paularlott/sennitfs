package nfs

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestMountsIn(t *testing.T) {
	info := `22 1 0:21 / / rw - overlay overlay rw
40 22 0:50 /x\040y /app rw shared:7 - fuse.sennit sennit:/demo rw
41 40 0:50 /x\040y/conf /app/conf ro - fuse.sennit sennit:/demo rw
42 40 0:9 / /app/a/b rw - tmpfs tmpfs rw
43 42 0:8 / /app/a/b/c rw - tmpfs tmpfs rw
44 22 0:50 / /all rw - fuse.sennit sennit:/demo rw
45 44 0:9 / /all/z rw - tmpfs tmpfs rw
`
	ours, l, err := mountsIn(info, "0:50")
	slices.Sort(l)
	if err != nil || !slices.Equal(l, []string{"/x y/a/b", "/x y/conf", "/z"}) {
		t.Error(l, err)
	}
	slices.SortFunc(ours, func(a, b mounted) int { return strings.Compare(a.root+fmt.Sprint(a.write), b.root+fmt.Sprint(b.write)) })
	for i := range ours {
		slices.Sort(ours[i].over)
	}
	if s := fmt.Sprint(ours); s != "[{/ true [/z]} {/x y/conf false []} {/x y true [/x y/a/b /x y/conf]}]" {
		t.Error(s)
	}
	for _, x := range []struct {
		p, dir string
		want   bool
	}{{"/a", "/", true}, {"/a/b", "/a", true}, {"/a", "/a", true}, {"/ab", "/a", false}, {"/", "/a", false}} {
		if below(x.p, x.dir) != x.want {
			t.Error(x)
		}
	}
	for _, bad := range []string{"", "x", "40 22 0:50 / /app rw - fuse.sennit x rw\n"} {
		if _, l, err := mountsIn(bad, "0:50"); err == nil {
			t.Error(bad, l)
		}
	}
	if _, _, err := mountsIn(info, ""); err == nil {
		t.Error("without a device")
	}
}
