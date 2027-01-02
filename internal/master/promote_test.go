package master_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/logstore"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
)

func (l *lab) promote(i int) *master.Promotion {
	l.t.Helper()
	p, err := master.Promote(l.data(i), l.peers[i].ID, l.peers[i].Addr, l.log)
	if err != nil {
		l.t.Fatal(err)
	}
	return p
}

// The active one of two masters is lost while files are written. The other has
// each that was acknowledged, goes on alone, and lets the lost one back only
// without its data.
func TestPromote(t *testing.T) {
	t.Parallel()
	l := newLab(t, 2, 3)
	c := l.client("gateway")
	if _, err := c.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 2}); err != nil {
		t.Fatal(err)
	}
	put(t, c, "first", "content")
	lost := l.active()
	left := 1 - lost

	n := 0
	for ; n < 30; n++ {
		put(t, c, fmt.Sprint("f", n), fmt.Sprint("content ", n))
	}
	l.stop(lost)
	l.stop(left)
	p := l.promote(left)
	if !p.All() || len(p.Others) != 1 || p.Others[0].ID != l.peers[lost].ID || p.Files != int64(n+1) {
		t.Errorf("%+v", p)
	}
	p.Drop() // changes nothing
	if _, err := os.Stat(l.data(left) + ".promote"); !os.IsNotExist(err) {
		t.Error("something is left:", err)
	}
	p = l.promote(left)
	old, err := p.Do()
	if err != nil {
		t.Fatal(err)
	}
	if has, err := master.HasData(old); !has || err != nil {
		t.Error("what it had isn't there:", err)
	}
	p.Drop()
	if _, err := master.Promote(l.data(left), l.peers[left].ID, l.peers[left].Addr, l.log); err == nil || !strings.Contains(err.Error(), "earlier time") {
		t.Error("twice:", err)
	}
	l.start(left)
	// A gateway that went on running needs nothing done to it.
	for i := range n {
		if s, err := get(t, c, fmt.Sprint("f", i)); err != nil || s != fmt.Sprint("content ", i) {
			t.Fatalf("file %d: %q, %v", i, s, err)
		}
	}
	put(t, c, "after", "written since")

	// The lost one comes back as it was.
	l.start(lost)
	l.wait("the lost master to stop", func() bool { return l.masters[lost].m.Node().Failed() != nil })
	put(t, c, "more", "with the lost one there")
	l.stop(lost)
	if err := os.RemoveAll(l.data(lost)); err != nil {
		t.Fatal(err)
	}
	l.start(lost)
	l.add(lost)
	put(t, c, "two", "on two again")
	if s, err := get(t, l.client("another"), "more"); err != nil || s != "with the lost one there" {
		t.Errorf("%q, %v", s, err)
	}
	if d := l.damaged(); d.Files != 0 {
		t.Errorf("%+v", d)
	}
}

// What the others had acknowledged with it counts, though this master was never
// told so.
func TestPromoteUntold(t *testing.T) {
	t.Parallel()
	l := newLab(t, 2, 1)
	c := l.client("gateway")
	if _, err := c.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 1}); err != nil {
		t.Fatal(err)
	}
	put(t, c, "known", "content")
	left := 1 - l.active()
	l.stop(0)
	l.stop(1)
	// As the active one sends it, and then is gone.
	s, err := logstore.Open(filepath.Join(l.data(left), "log"), logstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	at := s.Last()
	err = s.Append([]mlog.Entry{{Index: at.Index + 1, Epoch: at.Epoch, Data: meta.Encode(&meta.Command{Op: "bucket-create", Body: meta.Encode(&meta.CreateBucket{Name: "untold", Copies: 1})})}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.promote(left).Do(); err != nil {
		t.Fatal(err)
	}
	l.start(left)
	l.wait("the bucket", func() bool {
		b, err := c.Buckets(t.Context())
		return err == nil && len(b) == 2
	})
}

func TestPromoteRefused(t *testing.T) {
	t.Parallel()
	l := newLab(t, 3, 1)
	c := l.client("gateway")
	if _, err := c.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 1}); err != nil {
		t.Fatal(err)
	}
	refused := func(dir, id, want string) {
		t.Helper()
		if _, err := master.Promote(dir, id, "x:1", l.log); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, not %q", err, want)
		}
	}
	for i := range l.masters {
		l.stop(i)
	}
	refused(filepath.Join(l.dir, "nowhere"), "m1", "no data")
	refused(l.data(0), "m2", "isn't one of")
	// One of three may lack what the other two did.
	p := l.promote(0)
	if p.All() || len(p.Others) != 2 {
		t.Errorf("%+v", p)
	}
	if _, err := p.Do(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(l.data(0)+".before-promote", filepath.Join(l.dir, "away")); err != nil {
		t.Fatal(err)
	}
	refused(l.data(0), "m1", "only master already")
	l.start(0)
	put(t, c, "a", "file")
}
