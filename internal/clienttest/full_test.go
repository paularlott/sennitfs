package clienttest

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// When the chunk servers are full that is said soon, and not only once patience
// is over, also while the master still thinks that there is room.
func TestFullSaidSoon(t *testing.T) {
	cl, c, b := setup(t)
	i, err := c.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File, Mode: 0644})
	if err != nil {
		t.Fatal(err)
	}
	var masters, servers atomic.Bool
	cl.Room = func() (bool, error) {
		if masters.Load() {
			return true, &meta.Error{Code: meta.Full}
		}
		return false, nil
	}
	cl.Fail = func(what string) error {
		if servers.Load() && strings.HasPrefix(what, "put:") {
			return &meta.Error{Code: meta.Full}
		}
		return nil
	}
	write := func(n byte) error {
		_, err := c.WriteAt(t.Context(), i.Ino, []client.Span{{Data: bytes.Repeat([]byte{n}, 3_000_000)}}, 1)
		return err
	}
	if err := write(1); err != nil || c.Tight() || c.Room(t.Context(), b.ID) != nil {
		t.Fatal(err, c.Tight())
	}
	servers.Store(true)
	begun := time.Now()
	if err := write(2); meta.CodeOf(err) != meta.Full || time.Since(begun) > 10*time.Second {
		t.Fatal(err, "after", time.Since(begun))
	}
	masters.Store(true)
	begun = time.Now()
	if err := write(3); meta.CodeOf(err) != meta.Full || time.Since(begun) > time.Second {
		t.Fatal(err, "after", time.Since(begun))
	}
	if err := c.Room(t.Context(), b.ID); meta.CodeOf(err) != meta.Full || !c.Tight() {
		t.Fatal("room:", err)
	}
	masters.Store(false)
	servers.Store(false)
	time.Sleep(600 * time.Millisecond) // how long the answer is good for
	if err := c.Room(t.Context(), b.ID); err != nil {
		t.Fatal("no room:", err)
	}
	if err := write(4); err != nil {
		t.Fatal(err)
	}
}

// A draft without room for its content becomes an empty file, so that others can
// use the folder. One that is to replace a file doesn't: that would be lost.
func TestDraftWithoutRoom(t *testing.T) {
	r := newRules(t)
	d := r.held("d")
	if !r.draft(d, "one") || !r.draft(d, "x") {
		t.Fatal("no draft")
	}
	r.must(r.a.saveAll(t.Context()))
	two := r.replaced(d, "x", "new")
	r.a.Lookup(t.Context(), d, "y")
	if !r.draft(d, "y") {
		t.Fatal("no draft")
	}
	one, err := r.a.Lookup(t.Context(), d, "y")
	r.must(err)
	if _, err := r.a.EmptyDraft(t.Context(), two, 1, nil); meta.CodeOf(err) != meta.Full || !r.a.IsDraft(two) {
		t.Fatal("replaced a file by nothing:", err)
	}
	if i, err := r.a.EmptyDraft(t.Context(), one.Ino, 1, nil); err != nil || i.Size != 0 || r.a.IsDraft(one.Ino) {
		t.Fatal(i, err)
	}
}
