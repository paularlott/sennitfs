package master_test

import (
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// The active master does what a bucket's rules say, also one that has just taken
// over, and in a folder that is still being cloned. Old versions, locks and rules
// are in a copy of the metadata like all else.
func TestLifecycle(t *testing.T) {
	t.Parallel()
	l := newLab(t, 3, 2)
	c := l.client("gateway")
	ctx := t.Context()
	if _, err := c.CreateBucket(ctx, &meta.CreateBucket{Name: "files", Copies: 1, Lock: true}); err != nil {
		t.Fatal(err)
	}
	for n := range 250 { // more than one entry of the log has
		put(t, c, fmt.Sprintf("logs/%d", n), "a line")
	}
	put(t, c, "other", "stays")
	put(t, c, "other", "stays as well")
	yes := true
	if _, err := c.MarkObject(ctx, &meta.MarkObject{Bucket: "files", Path: "logs/7", Hold: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.TakeSnapshot(ctx, &meta.TakeSnapshot{Bucket: "files", Name: "before"}); err != nil {
		t.Fatal(err)
	}
	b, err := c.Bucket(ctx, "files")
	if err != nil {
		t.Fatal(err)
	}
	logs, err := c.Lookup(ctx, b.Root, "logs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Make(ctx, &meta.Make{Parent: b.Root, Name: "logs2", Kind: meta.Dir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	two, err := c.Lookup(ctx, b.Root, "logs2")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Do(ctx, "clone", &meta.Clone{From: logs.Ino, Ino: two.Ino}, nil); err != nil {
		t.Fatal(err)
	}
	today := time.Now().Truncate(24 * time.Hour).UnixNano()
	if _, err := c.SetLifecycle(ctx, "files", []meta.LifeRule{{ID: "logs", Prefix: "logs", Date: today}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4900 * time.Millisecond) // about when it begins
	l.stop(2)                           // the active one

	list := func() (current, old, markers int) {
		q := &meta.QVersions{Bucket: "files", Prefix: "logs", Max: 1000}
		for {
			p, err := c.Versions(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range p.Versions {
				switch {
				case v.Marker:
					markers++
				case v.Path == "logs2/":
				case v.Latest:
					current++
				default:
					old++
				}
			}
			if q.AfterPath, q.AfterID = p.NextPath, p.NextID; p.NextPath == "" {
				return current, old, markers
			}
		}
	}
	l.wait("the logs to go", func() bool { n, _, _ := list(); return n == 1 })
	if n, old, markers := list(); n != 1 || old != 499 || markers != 499 {
		t.Errorf("%d are left, %d are older versions, under %d markers", n, old, markers)
	}
	if s, err := get(t, c, ".snapshots/before/logs/200"); err != nil || s != "a line" {
		t.Errorf("in the snapshot: %q %v", s, err)
	}
	if s, err := get(t, c, "logs/7"); err != nil || s != "a line" {
		t.Errorf("the one that is held: %q %v", s, err)
	}
	want, err := c.Versions(ctx, &meta.QVersions{Bucket: "files", Max: 1000})
	if err != nil {
		t.Fatal(err)
	}

	f := l.copy(1)
	for i := range l.masters {
		l.stop(i)
		if err := os.RemoveAll(l.data(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := master.Rescue(l.data(0), "m1", l.peers[0].Addr, f, wire.Ring{l.key}, l.log); err != nil {
		t.Fatal(err)
	}
	l.start(0)
	got, err := c.Versions(ctx, &meta.QVersions{Bucket: "files", Max: 1000})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("versions are others after a rescue: %v", err)
	}
	if r, err := c.Lifecycle(ctx, "files"); err != nil || len(r.Rules) != 1 || r.Rules[0].ID != "logs" {
		t.Errorf("rules after a rescue: %+v %v", r, err)
	}
	_, err = c.RemoveVersion(ctx, &meta.RemoveObject{Bucket: "files", Path: "logs/7", Version: versionOf(want, "logs/7")})
	if meta.CodeOf(err) != meta.Retained {
		t.Errorf("a locked version after a rescue: %v", err)
	}
	// An older one can still be read.
	o, err := c.Versions(ctx, &meta.QVersions{Bucket: "files", Prefix: "other", Max: 9})
	if err != nil || len(o.Versions) != 2 {
		t.Fatalf("%+v %v", o, err)
	}
	if v, err := c.Version(ctx, &meta.QVersion{Bucket: "files", Path: "other", ID: o.Versions[1].ID}); err != nil || v.Inode == nil || v.Inode.Size != 5 {
		t.Errorf("%+v %v", v, err)
	}
}

func versionOf(l *meta.VersionList, path string) string {
	for _, v := range l.Versions {
		if v.Path == path {
			return v.ID
		}
	}
	return ""
}
