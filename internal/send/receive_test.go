package send_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/send"
)

func (x *side) snap(name string) {
	x.Helper()
	_, err := x.s.TakeSnapshot(x.Context(), &meta.TakeSnapshot{Bucket: "demo", Name: name})
	x.must(err)
}

func (x *side) drop(name string) {
	x.Helper()
	x.must(x.s.DeleteSnapshot(x.Context(), "demo", name))
}

// A cluster is sent to another and lost. A new one gets all back, also as it was
// before the last time, and is then sent again without its content.
func TestGetBack(t *testing.T) {
	a, backup, b := newSide(t, 65536), newSide(t, 65536), newSide(t, 65536)
	ctx := t.Context()
	get := func(from, to *side, source, dest string, o send.Options) *send.Result {
		t.Helper()
		r, err := send.Send(ctx, from.s, to.s, source, dest, o)
		t.Log(source, "to", dest, err)
		from.must(err)
		return r
	}
	a.make("d", meta.Dir, "")
	a.make("d/link", meta.Symlink, "f3")
	for n := range 40 {
		a.write(a.make(fmt.Sprintf("d/f%d", n), meta.File, "").Ino, 0, bytes.Repeat([]byte{byte(n)}, 3000*n))
	}
	get(a, backup, "demo", "demo/copy", send.Options{})
	backup.snap("good")
	good := a.all("")
	a.write(a.at("d/f5").Ino, 0, []byte("damaged"))
	a.must(a.s.Remove(ctx, a.at("d").Ino, "f6", false))
	get(a, backup, "demo", "demo/copy", send.Options{})
	backup.snap("bad")
	bad := a.all("")

	// a is gone from here on.
	r := get(backup, b, "demo/copy", "demo", send.Options{Snapshot: send.Latest})
	if r.Snapshot != "bad" || !r.Whole {
		t.Errorf("the newest: %+v", r)
	}
	same(t, bad, b.all(""))
	r = get(backup, b, "demo/copy", "demo", send.Options{Snapshot: "good", Keep: 1 << 40})
	if r.Whole || r.Files != 2 {
		t.Errorf("one before that: %+v", r)
	}
	same(t, good, b.all(""))
	if l, err := b.s.Snapshots(ctx, "demo"); err != nil || len(l) != 1 || !strings.HasPrefix(l[0].Name, "send_") || l[0].For != "" {
		t.Errorf("kept here: %+v %v", l, err)
	}
	if l, _ := backup.s.Snapshots(ctx, "demo"); len(l) != 2 {
		t.Errorf("the source has %d snapshots, not its own two", len(l))
	}
	r = get(b, backup, "demo", "demo/copy", send.Options{})
	if !r.Whole || r.Files != 2 {
		t.Errorf("sent to the backup again: %+v", r)
	}
	same(t, good, backup.all("copy"))
}

func TestFromSnapshot(t *testing.T) {
	a, b := newSide(t, 4096), newSide(t, 4096)
	ctx := t.Context()
	get := func(name string) (*send.Result, error) {
		return send.Send(ctx, a.s, b.s, "demo/d", "demo/to", send.Options{Snapshot: name})
	}
	a.make("d", meta.Dir, "")
	f := a.make("d/f", meta.File, "").Ino
	a.write(f, 0, []byte("one"))
	for _, name := range []string{send.Latest, "x"} {
		if _, err := get(name); err == nil || !strings.Contains(err.Error(), "has none") {
			t.Error("without a snapshot:", err)
		}
	}
	a.snap("x")
	_, err := get("x")
	a.must(err)
	r, err := get("x")
	a.must(err)
	if r.Whole || !r.Again || r.Files+r.Changed+r.Same != 0 {
		t.Errorf("the same again: %+v", r)
	}
	b.must(b.s.Remove(ctx, b.at("to").Ino, "f", false))
	r, err = send.Send(ctx, a.s, b.s, "demo/d", "demo/to", send.Options{Snapshot: "x", All: true})
	a.must(err)
	if r.Again || r.Files != 1 {
		t.Errorf("one that was deleted there, with all compared: %+v", r)
	}
	// One that is kept for sending elsewhere isn't the latest.
	_, err = send.Send(ctx, a.s, b.s, "demo/d", "demo/elsewhere", send.Options{})
	a.must(err)
	r, err = get(send.Latest)
	a.must(err)
	if r.Snapshot != "x" {
		t.Error("the latest is", r.Snapshot)
	}

	// Another with the name of one that is gone is another.
	a.drop("x")
	a.write(f, 0, []byte("two"))
	a.make("d/new", meta.File, "")
	a.snap("x")
	r, err = get("x")
	a.must(err)
	if !r.Whole {
		t.Errorf("another with the same name: %+v", r)
	}
	same(t, a.all("d"), b.all("to"))

	// Cut off between two, and then back to the first of them.
	was := a.all("d")
	for n := range 20 {
		a.write(a.make(fmt.Sprintf("d/n%d", n), meta.File, "").Ino, 0, []byte("more"))
	}
	a.write(f, 0, []byte("six"))
	a.snap("y")
	b.fails.Store(8)
	if _, err = get("y"); err == nil {
		t.Error("it wasn't cut off")
	}
	b.fails.Store(0)
	r, err = get("x")
	a.must(err)
	if r.Whole {
		t.Errorf("back to the first: %+v", r)
	}
	same(t, was, b.all("to"))
	_, err = get("y")
	a.must(err)
	same(t, a.all("d"), b.all("to"))
}
