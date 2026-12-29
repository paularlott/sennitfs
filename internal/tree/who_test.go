package tree_test

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/tree"
)

func (r *rig) own(p string, uid, gid, mode uint32) {
	r.Helper()
	_, err := r.s.SetAttr(r.Context(), &meta.SetAttr{Ino: r.at(p).Ino, Attrs: meta.Attrs{UID: &uid, GID: &gid, Mode: &mode}})
	r.must(err)
}

// A user gets only what they may read, and it belongs to them.
func TestAsUser(t *testing.T) {
	r := setup(t, 1, 1)
	add := func(p string, kind meta.Kind, uid, gid, mode uint32) {
		t.Helper()
		r.make(p, kind, map[meta.Kind]string{meta.File: "x" + p, meta.Symlink: "to"}[kind])
		if kind != meta.Symlink {
			r.own(p, uid, gid, mode)
		}
	}
	big := strings.Repeat("0123456789abcdef", 1200*256)
	add("demo/s", meta.Dir, 1, 1, 0755)
	add("demo/s/open", meta.File, 1, 1, 06755)
	add("demo/s/group", meta.File, 1, 50, 0640)
	add("demo/s/shut", meta.File, 1, 1, 0640)
	add("demo/s/mine-not", meta.File, 1000, 1, 0044) // the owner's bits count
	add("demo/s/link", meta.Symlink, 0, 0, 0)
	add("demo/s/dir", meta.Dir, 1, 1, 0755)
	add("demo/s/dir/f", meta.File, 1, 1, 0644)
	add("demo/s/team", meta.Dir, 1, 50, 02775)
	add("demo/s/noread", meta.Dir, 1, 1, 0711)
	add("demo/s/noread/f", meta.File, 1, 1, 0644)
	add("demo/s/nolook", meta.Dir, 1, 1, 0744)
	add("demo/s/nolook/f", meta.File, 1, 1, 0644)
	r.make("demo/s/big", meta.File, big)
	r.own("demo/s/big", 1, 1, 04755)

	add("demo/d", meta.Dir, 1, 1, 0777)
	add("demo/shut", meta.Dir, 1, 1, 0755)
	add("demo/sticky", meta.Dir, 1, 1, 01777)
	add("demo/shared", meta.Dir, 1, 70, 02777)
	who := &tree.Who{UID: 1000, GID: 1000, Groups: []uint32{50}}
	var failed map[string]string
	try := func(from, to string, o tree.Options) (*tree.Result, error) {
		failed = map[string]string{}
		o.As, o.Failed = who, func(p, why string) { failed[p] = why }
		return tree.Copy(t.Context(), r.s, from, to, o)
	}
	is := func(p string, uid, gid, mode uint32) {
		t.Helper()
		if i := r.at(p); i.UID != uid || i.GID != gid || i.Mode != mode {
			t.Errorf("%s is %d:%d %o, not %d:%d %o", p, i.UID, i.GID, i.Mode, uid, gid, mode)
		}
	}
	res, err := try("demo/s", "demo/d/new", tree.Options{})
	r.must(err)
	if want := (map[string]string{"shut": "permission denied", "mine-not": "permission denied", "noread": "permission denied", "nolook": "permission denied"}); !maps.Equal(failed, want) || res.Failed != 4 {
		t.Error("not copied:", failed)
	}
	got := r.all("demo/d/new")
	if len(got) != 8 {
		t.Error("there are", len(got))
	}
	is("demo/d/new", 1000, 1000, 0755)
	is("demo/d/new/open", 1000, 1000, 0755)
	is("demo/d/new/big", 1000, 1000, 0755)
	is("demo/d/new/group", 1000, 50, 0640)
	is("demo/d/new/dir/f", 1000, 1000, 0644)
	is("demo/d/new/team", 1000, 50, 02775)
	if i := r.at("demo/d/new/link"); i.UID != 1000 {
		t.Error("the link is of", i.UID)
	}
	if res, err = try("demo/s", "demo/d/new", tree.Options{}); err != nil || res.Files+res.Changed != 0 || res.Failed != 4 {
		t.Errorf("again: %+v %v", res, err)
	}

	// Below a folder with setgid the group is that of the folder.
	_, err = try("demo/s", "demo/shared/x", tree.Options{})
	r.must(err)
	_, err = try("demo/s", "demo/shared", tree.Options{})
	r.must(err)
	is("demo/shared/dir", 1000, 70, 02755)
	is("demo/shared/dir/f", 1000, 70, 0644)
	is("demo/shared/big", 1000, 70, 0755)
	is("demo/shared/group", 1000, 50, 0640)
	is("demo/shared", 1, 70, 02777)

	// They can't make, replace or delete where they couldn't otherwise.
	before := r.all("demo/shut")
	if _, err = try("demo/s", "demo/shut/new", tree.Options{}); err == nil {
		t.Error("a folder was made")
	}
	if res, err = try("demo/s", "demo/shut", tree.Options{}); err != nil || res.Files+res.Folders+res.Links > 0 || res.Failed != 10 {
		t.Errorf("%+v %v", res, err)
	}
	add("demo/shut/old", meta.File, 1000, 1, 0666)
	add("demo/shut/sub", meta.Dir, 1, 1, 0777)
	add("demo/shut/sub/x", meta.File, 1, 1, 0600)
	before = r.all("demo/shut")
	if res, err = try("demo/s/dir", "demo/shut", tree.Options{Delete: true}); err != nil || res.Deleted > 0 {
		t.Errorf("%+v %v", res, err)
	}
	r.same(r.all("demo/shut"), before)
	add("demo/sticky/f", meta.File, 1, 1, 0666)
	add("demo/sticky/other", meta.File, 1, 1, 0666)
	add("demo/sticky/own", meta.File, 1000, 1, 0600)
	add("demo/sticky/full", meta.Dir, 1000, 1, 0700)
	add("demo/sticky/full/in", meta.Dir, 1, 1, 0755)
	add("demo/sticky/full/in/x", meta.File, 1, 1, 0666)
	if res, err = try("demo/s/dir", "demo/sticky", tree.Options{Delete: true}); err != nil || res.Deleted != 1 {
		t.Errorf("%+v %v", res, err)
	}
	if l := r.all("demo/sticky"); len(l) != 6 || !strings.HasSuffix(l["f"], "xdemo/sticky/f") {
		t.Error("there are", l)
	}
	// Another's file that is the same is left.
	add("demo/d/same", meta.Dir, 1, 1, 0777)
	_, err = tree.Copy(t.Context(), r.s, "demo/s/dir", "demo/d/same", tree.Options{})
	r.must(err)
	r.own("demo/d/same", 1, 1, 0777)
	if res, err = try("demo/s/dir", "demo/d/same", tree.Options{}); err != nil || res.Same != 1 || res.Failed > 0 {
		t.Errorf("%+v %v", res, err)
	}
	is("demo/d/same/f", 1, 1, 0644)
	r.own("demo/s", 1, 1, 0700)
	if res, err = try("demo/s", "demo/d/none", tree.Options{}); err != nil || res.Failed != 1 || len(r.all("demo/d/none")) != 1 {
		t.Errorf("%+v %v", res, err)
	}
	for n, x := range []struct {
		uid, gid int64
		ok       bool
	}{{-1, -1, true}, {1000, 50, true}, {1000, 1000, true}, {-1, 51, false}, {0, -1, false}, {1000, 0, false}} {
		id := func(v int64) *uint32 {
			if v < 0 {
				return nil
			}
			u := uint32(v)
			return &u
		}
		if who.Asks(id(x.uid), id(x.gid)) != x.ok {
			t.Error("asks", fmt.Sprint(n))
		}
	}
}

// What changes after it was looked at counts: each is a user who was allowed
// something, and isn't any more when it is done.
func TestChangedMeanwhile(t *testing.T) {
	who := &tree.Who{UID: 1000, GID: 1000}
	for name, x := range map[string]struct {
		at   string // the request before which it changes
		do   func(r *rig)
		o    tree.Options
		fail string
		has  string
	}{
		"source closed":        {"command:copy", func(r *rig) { r.own("demo/s/f", 1, 1, 0600); r.write(r.at("demo/s/f").Ino, "secret") }, tree.Options{}, "f", ""},
		"large source closed":  {"command:build", func(r *rig) { r.own("demo/s/big", 1, 1, 0600); r.write(r.at("demo/s/big").Ino, "secret") }, tree.Options{}, "big", ""},
		"folder closed":        {"command:copy", func(r *rig) { r.own("demo/d", 1, 1, 0755) }, tree.Options{}, "f", ""},
		"nothing to delete in": {"command:remove", func(r *rig) { r.own("demo/d", 1, 1, 01777); r.own("demo/d/old", 1, 1, 0666) }, tree.Options{Delete: true}, "old", "xold"},
		"another's file": {"command:remove", func(r *rig) {
			r.must(r.s.Remove(r.Context(), r.at("demo/d").Ino, "old", false))
			r.make("demo/d/old", meta.File, "of another")
		}, tree.Options{Delete: true}, "old", "of another"},
		"given to another": {"command:copy", func(r *rig) { r.own("demo/d/same", 1, 1, 0600) }, tree.Options{}, "/same", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := setup(t, 1, 1)
			r.make("demo/s", meta.Dir, "")
			r.own("demo/s", 1, 1, 0755)
			r.make("demo/s/f", meta.File, "open")
			r.own("demo/s/f", 1, 1, 0644)
			if x.fail == "big" {
				r.make("demo/s/big", meta.File, strings.Repeat("0123456789abcdef", 1200*256))
				r.own("demo/s/big", 1, 1, 0644)
			}
			r.make("demo/d", meta.Dir, "")
			r.own("demo/d", 1, 1, 0777)
			r.make("demo/d/old", meta.File, "xold")
			if x.fail == "/same" {
				for _, p := range []string{"demo/s/same", "demo/d/same"} {
					r.make(p, meta.File, "same")
					r.time(p, 5000)
				}
				r.own("demo/s/same", 1, 1, 0644)
				r.own("demo/d/same", 1000, 1000, 0600)
			}
			other := *r
			other.s = r.c.Client("other")
			defer other.s.Close()
			done, busy := false, false
			r.c.Fail = func(what string) error {
				r.mu.Lock()
				now := what == x.at && !done && !busy
				busy = busy || now
				r.mu.Unlock()
				if now {
					x.do(&other)
					r.mu.Lock()
					done, busy = true, false
					r.mu.Unlock()
				}
				return nil
			}
			failed := map[string]string{}
			o := x.o
			o.As, o.Failed = who, func(p, why string) { failed[p] = why }
			_, err := tree.Copy(t.Context(), r.s, "demo/s", "demo/d", o)
			r.c.Fail = nil
			if err != nil || !done || failed[x.fail] == "" {
				t.Errorf("%v, changed: %v, failed: %v", err, done, failed)
			}
			got := r.all("demo/d")
			if x.fail == "/same" {
				if i := r.at("demo/d/same"); i.UID != 1 || i.Mode != 0600 {
					t.Error("it was taken back:", i)
				}
			} else if x.has != "" && !strings.HasSuffix(got[x.fail], x.has) || x.has == "" && got[x.fail] != "" {
				t.Errorf("%s is %.60q", x.fail, got[x.fail])
			}
			for k, v := range got {
				if strings.Contains(v, "secret") {
					t.Error(k, "has the secret")
				}
			}
		})
	}
}
