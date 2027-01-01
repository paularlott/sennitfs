package ui

import (
	"bytes"
	"net/url"
	"strings"
	"testing"
)

type listed struct {
	Schedule  schedule
	Snapshots []snapshot
}

func (r *rig) content(path string) string {
	r.t.Helper()
	w := r.send("GET", "/api/buckets/media/download?path="+url.QueryEscape(path), "")
	if w.Code != 200 {
		return w.Result().Status
	}
	return w.Body.String()
}

func TestSnapshots(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"media","copies":1}`, nil)
	r.put("media", "site/a b.txt", []byte("first"))
	r.put("media", "site/deep/x", []byte("x"))
	var l listed
	r.ok("GET", "/api/buckets/media/snapshots", "", &l)
	if l.Snapshots == nil || len(l.Snapshots) != 0 || l.Schedule.Folder != ".snapshots" || l.Schedule.Rules == nil {
		t.Fatalf("%+v", l)
	}
	var one snapshot
	r.ok("POST", "/api/buckets/media/snapshots", `{"name":"before","keep":3600}`, &one)
	if one.Name != "before" || one.Path != ".snapshots/before" || one.Items != 4 || one.Bytes != 6 || one.Until-one.At != 3600e3 {
		t.Errorf("%+v", one)
	}
	r.put("media", "site/a b.txt", []byte("second"))
	r.ok("POST", "/api/buckets/media/snapshots", `{}`, &one)
	if len(one.Name) != len("2006-01-02_150405") || one.Until != 0 {
		t.Errorf("%+v", one)
	}
	r.ok("GET", "/api/buckets/media/snapshots", "", &l)
	if len(l.Snapshots) != 2 || l.Snapshots[1].Name != "before" {
		t.Errorf("%+v", l)
	}
	if got := r.content(".snapshots/before/site/a b.txt"); got != "first" {
		t.Error(got)
	}
	var f folder
	if r.ok("GET", "/api/buckets/media/files?path=.snapshots%2Fbefore%2Fsite", "", &f); f.Snapshot != "before" || len(f.Entries) != 2 {
		t.Errorf("%+v", f)
	}
	f = folder{}
	if r.ok("GET", "/api/buckets/media/files", "", &f); f.Snapshot != "" || len(f.Entries) != 1 {
		t.Errorf("%+v", f)
	}

	// Nothing in one can be changed.
	in := "/api/buckets/media/files?path=.snapshots%2Fbefore%2Fsite"
	r.refused(403, "PUT", in+"&name=new", "x")
	r.refused(403, "POST", strings.Replace(in, "files", "folders", 1)+"&name=new", "")
	r.refused(403, "DELETE", in+"%2Fa%20b.txt", "")

	back := func(from, to string) string { return `{"from":"` + from + `","to":"` + to + `"}` }
	r.ok("POST", "/api/buckets/media/restore", back(".snapshots/before/site", "site-restored"), nil)
	r.ok("POST", "/api/buckets/media/restore", back(".snapshots/before/site/a+b.txt", "site/old.txt"), nil)
	if a, b, c := r.content("site-restored/a b.txt"), r.content("site/old.txt"), r.content("site/a b.txt"); a != "first" || b != "first" || c != "second" {
		t.Error(a, b, c)
	}
	r.refused(409, "POST", "/api/buckets/media/restore", back(".snapshots/before/site", "site"))
	r.refused(409, "POST", "/api/buckets/media/restore", back(".snapshots/before/site/a+b.txt", "site/old.txt"))
	r.refused(404, "POST", "/api/buckets/media/restore", back(".snapshots/before/site/a+b.txt", "nowhere/old.txt"))
	r.refused(404, "POST", "/api/buckets/media/restore", back(".snapshots/before/none", "new"))
	r.refused(400, "POST", "/api/buckets/media/restore", back(".snapshots/before/site", "../x"))
	r.refused(400, "POST", "/api/buckets/media/restore", back(".snapshots/before/site", ""))

	var sch schedule
	r.ok("PUT", "/api/buckets/media/snapshots", `{"rules":[{"every":86400,"keep":2592000},{"every":3600,"keep":172800}]}`, &sch)
	if len(sch.Rules) != 2 || sch.Rules[0] != (snapRule{3600, 172800, false}) || sch.Folder != ".snapshots" {
		t.Errorf("%+v", sch)
	}
	r.ok("PUT", "/api/buckets/media/snapshots", `{"rules":[{"every":86400,"keep":2592000,"lock":true}]}`, &sch)
	if len(sch.Rules) != 1 || !sch.Rules[0].Lock {
		t.Errorf("%+v", sch)
	}
	r.refused(400, "POST", "/api/buckets/media/snapshots", `{"name":"locked","lock":true}`)
	r.ok("POST", "/api/buckets/media/snapshots", `{"name":"locked","keep":3600,"lock":true}`, &one)
	if one.Locked == 0 || one.Locked != one.Until {
		t.Errorf("%+v", one)
	}
	r.refused(403, "DELETE", "/api/buckets/media/snapshots/locked", "")
	r.refused(400, "PUT", "/api/buckets/media/snapshots", `{"rules":[{"every":0,"keep":2592000}]}`)
	r.refused(400, "PUT", "/api/buckets/media/snapshots", `{"rules":[{"every":1,"keep":2592000}]}`)
	r.refused(400, "PUT", "/api/buckets/media/snapshots", `{"rules":[],"folder":"plain"}`)
	r.ok("PUT", "/api/buckets/media/snapshots", `{"rules":[]}`, nil)

	r.refused(404, "DELETE", "/api/buckets/media/snapshots/none", "")
	r.ok("DELETE", "/api/buckets/media/snapshots/before", "", nil)
	r.ok("GET", "/api/buckets/media/snapshots", "", &l)
	if len(l.Snapshots) != 2 {
		t.Errorf("%+v", l)
	}
}

func TestUpload(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"media","copies":1,"uid":5,"gid":6}`, nil)
	big := string(bytes.Repeat([]byte("0123456789abcdef"), 2*maxBody/16))
	r.ok("PUT", "/api/buckets/media/files?name=big", big, nil)
	if r.content("big") != big {
		t.Error("not what was uploaded")
	}
	r.refused(409, "PUT", "/api/buckets/media/files?name=big", "x")
	r.ok("PUT", "/api/buckets/media/files?name=big&replace=1", "x", nil)
	r.ok("PUT", "/api/buckets/media/files?name=none", "", nil)
	r.ok("POST", "/api/buckets/media/folders?name=new+one", "", nil)
	r.refused(409, "POST", "/api/buckets/media/folders?name=new+one", "")
	r.refused(409, "PUT", "/api/buckets/media/files?name=new+one&replace=1", "x")
	r.ok("PUT", "/api/buckets/media/files?path=new%20one&name=%C3%9C", "in it", nil)
	if a, b, c := r.content("big"), r.content("none"), r.content("new one/Ü"); a != "x" || b != "" || c != "in it" {
		t.Error(a, b, c)
	}
	var f folder
	r.ok("GET", "/api/buckets/media/files", "", &f)
	if len(f.Entries) != 3 || f.Entries[0].UID != 5 || f.Entries[0].GID != 6 || f.Entries[0].Mode != "rw-r--r--" {
		t.Errorf("%+v", f)
	}
	r.refused(400, "PUT", "/api/buckets/media/files?name=a%2Fb", "x")
	r.refused(400, "PUT", "/api/buckets/media/files", "x")
	r.refused(400, "PUT", "/api/buckets/media/files?path=big&name=x", "x")
	r.refused(404, "PUT", "/api/buckets/media/files?path=nowhere&name=x", "x")
	r.refused(409, "DELETE", "/api/buckets/media/files?path=new+one", "")
	r.ok("DELETE", "/api/buckets/media/files?path=new+one/%C3%9C", "", nil)
	r.ok("GET", "/api/buckets/media/files", "", &f)
	if len(f.Entries) == 3 { // else it went with its last file, as over S3
		r.ok("DELETE", "/api/buckets/media/files?path=new+one", "", nil)
	}
	r.refused(400, "DELETE", "/api/buckets/media/files", "")
}
