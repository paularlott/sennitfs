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
