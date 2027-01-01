package master

import (
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Full servers and servers that are away aren't the same: waiting helps only for
// those that are away.
func TestAllocateFull(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	ask := func(reserve bool) (*meta.Allocation, meta.Code) {
		a, err := r.term.allocate(&meta.QAllocate{Bucket: r.bucket.ID, Chunks: []meta.Want{{Hash: meta.Hash{1}, Size: piece}}, Reserve: reserve})
		return a, meta.CodeOf(err)
	}
	free := func(l ...uint64) {
		for i, f := range l {
			r.disk(diskKey{[]string{"s1", "s2", "s3"}[i], []string{"s1-d0", "s2-d0", "s3-d0"}[i]}).Free = f
		}
	}
	if a, code := ask(false); code != "" || a.Tight {
		t.Fatal(a, code)
	}
	free(size/20, size/2, size/2)
	if a, code := ask(false); code != "" || a.Tight || len(a.Items[0].Servers) != 2 {
		t.Fatal("one is nearly full:", a, code)
	}
	free(margin-1, margin+1, size/2) // the second has room, though not for long
	r.disk(diskKey{"s2", "s2-d0"}).Total = 2 * size
	if a, code := ask(false); code != "" || !a.Tight {
		t.Fatal("two will soon be full:", a, code)
	}
	r.disk(diskKey{"s2", "s2-d0"}).Total = size
	free(margin-1, margin-1, size/2)
	if _, code := ask(false); code != meta.Full {
		t.Fatal("two are full:", code)
	}
	if _, code := ask(true); code != "" {
		t.Fatal("what is kept for journals isn't given:", code)
	}
	free(0, 0, 0)
	if _, code := ask(true); code != meta.Full {
		t.Fatal("given what isn't there:", code)
	}
	r.term.mu.Lock()
	delete(r.term.live, "s1")
	delete(r.term.live, "s2")
	r.term.mu.Unlock()
	if _, code := ask(false); code != meta.Unavailable {
		t.Fatal("two are away:", code)
	}
}

// What can't be written or repaired for lack of room is said, and only then.
func TestSpace(t *testing.T) {
	r := newRig(t, 2, 1, 1, 1)
	space := func(under uint64) meta.Space {
		p, err := r.term.places()
		if err != nil {
			t.Fatal(err)
		}
		s := &meta.Status{Repair: meta.RepairStatus{Under: under}}
		for id, l := range r.term.live {
			s.Servers = append(s.Servers, meta.ServerStatus{Server: meta.Server{ID: id}, Up: true, DiskStats: l.hello.Disks})
		}
		x, err := r.term.space(p, s)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	r.term.m.cfg.Timing.ScanEvery = 10 * time.Minute
	if d := r.term.scanAfter(time.Second); d != 10*time.Minute {
		t.Fatal("looks through the chunks after", d, "with room")
	}
	if x := space(5); x.Full != "" || x.Waits != "" || len(x.Filling) > 0 {
		t.Fatalf("%+v", x)
	}
	r.disk(diskKey{"s1", "s1-d0"}).Free = 0
	if x := space(5); x.Full != "" || x.Waits != "" || len(x.Filling) != 1 {
		t.Fatalf("one is full: %+v", x)
	}
	r.disk(diskKey{"s2", "s2-d0"}).Free = 0
	if x := space(5); x.Full == "" || x.Waits == "" || len(x.Filling) != 2 {
		t.Fatalf("two are full: %+v", x)
	}
	if x := space(0); x.Waits != "" {
		t.Fatalf("nothing waits: %+v", x)
	}
	for took, want := range map[time.Duration]time.Duration{time.Second: time.Minute, 20 * time.Second: 200 * time.Second, time.Hour: 10 * time.Minute} {
		if d := r.term.scanAfter(took); d != want {
			t.Fatal("after a round of", took, "the next one is after", d, "without room, not", want)
		}
	}
}

// Everything that frees something is done while the masters lack room.
func TestGrows(t *testing.T) {
	for _, op := range []string{"remove", "remove-many", "remove-tree", "trees-drop", "remove-object", "bucket-delete", "snapshot-delete", "snapshots-drop", "discard", "upload-end", "truncate",
		"purge", "condemn", "condemn-unused", "condemn-leftovers", "deleted", "copies-add", "copies-lose", "journal-seal", "journal-taken", "session-open",
		"session-renew", "session-end", "unlock", "server-put", "init"} {
		if meta.Grows(op) {
			t.Error(op, "is refused without room")
		}
	}
	for _, op := range []string{"make", "patch", "put-object", "copy", "upload-part"} {
		if !meta.Grows(op) {
			t.Error(op, "isn't refused without room")
		}
	}
}
