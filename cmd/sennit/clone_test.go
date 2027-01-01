package main

import "testing"

func TestMounted(t *testing.T) {
	info := `22 1 0:21 / / rw - overlay overlay rw
40 22 0:50 / /code rw,relatime shared:7 - fuse.sennit sennit:/demo/a\040b rw,user_id=0
41 40 0:51 / /code/tmp rw - tmpfs tmpfs rw
42 22 0:52 / /all rw - fuse.sennit sennit:/ rw
43 22 0:50 /sub /bound rw - fuse.sennit sennit:/demo/a\040b rw
44 22 0:53 / /over rw - fuse.sennit sennit:/demo rw
45 22 0:54 / /over rw - tmpfs tmpfs rw
`
	for path, want := range map[string]string{
		"/code": "demo/a b", "/code/x/y": "demo/a b/x/y", "/code/tmp/x": "", "/codex": "", "/": "",
		"/all/demo/x": "demo/x", "/all": "/", "/bound/z": "demo/a b/sub/z", "/over/x": "",
	} {
		if got, ok := mounted(info, path); got != want || ok != (want != "") {
			t.Errorf("%s is %q, not %q", path, got, want)
		}
	}
}

func TestStored(t *testing.T) {
	for p, want := range map[string]string{
		"demo:": "demo", "demo:a/b/": "demo/a/b", "demo:/a": "demo/a", "demo::a": "demo/a", "demo::": "demo", "my.bucket-1:a:b": "my.bucket-1/a:b",
		"demo:../x": "", "demo:a//b": "", "": "",
		// On this machine, and under no mount.
		"demo": "", "demo/a": "", "./demo:a": "", "/demo:a": "", "ab:c": "", "a/bcd:e": "", ":a": "", "..": "",
	} {
		if got, err := stored(p); got != want || (err == nil) != (want != "") {
			t.Errorf("%q is %q, not %q: %v", p, got, want, err)
		}
	}
}

func TestExplicit(t *testing.T) {
	for p, want := range map[string]string{"demo:a/b": "demo/a/b", "demo:": "demo", "/mnt/demo/a": "", "a": "", "./demo:a": "", ".": "", "": "", "demo:a/../b": ""} {
		if got, err := explicit(p); got != want || (err == nil) != (want != "") {
			t.Errorf("%q is %q, not %q: %v", p, got, want, err)
		}
	}
}

func TestChown(t *testing.T) {
	n := func(p *uint32) int64 {
		if p == nil {
			return -1
		}
		return int64(*p)
	}
	for s, want := range map[string][2]int64{"": {-1, -1}, "33:34": {33, 34}, "33": {33, -1}, "33:": {33, -1}, ":34": {-1, 34}, "0:0": {0, 0}, "root": {0, -1}} {
		if uid, gid, err := owners(s); err != nil || n(uid) != want[0] || n(gid) != want[1] {
			t.Errorf("%q is %d:%d, %v", s, n(uid), n(gid), err)
		}
	}
	for _, s := range []string{"-1", "no such user", "1:no such group", "4294967296"} {
		if _, _, err := owners(s); err == nil {
			t.Errorf("%q is taken", s)
		}
	}
}
