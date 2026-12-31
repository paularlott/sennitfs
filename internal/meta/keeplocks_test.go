package meta

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// TestGiveLocksLate: a request to give locks back that arrives after they were
// kept anew changes nothing, and neither does one of a session that keeps none.
func TestGiveLocksLate(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := uint64(0)
	do := func(session uint64, op string, body, out any) *Reply {
		t.Helper()
		at++
		c := NewCommand(op, body)
		c.Now, c.Session, c.Seq = int64(at), session, at
		r, err := s.Apply([]mlog.Entry{{Index: at, Epoch: 64, Data: Encode(c)}})
		if err != nil {
			t.Fatal(err)
		}
		if x := r[0].(*Reply); out != nil && x.Err == nil {
			if err := Decode(x.Body, out); err != nil {
				t.Fatal(err)
			}
		}
		return r[0].(*Reply)
	}
	do(0, "init", &Init{ChunkSize: 4096}, nil)
	var b Bucket
	do(0, "bucket-create", &CreateBucket{Name: "demo", Copies: 1}, &b)
	var i Inode
	do(0, "make", &Make{Parent: b.Root, Name: "f", Kind: File}, &i)
	var one, two Session
	do(0, "session-open", &OpenSession{Gateway: "one"}, &one)
	do(0, "session-open", &OpenSession{Gateway: "two"}, &two)
	lock := Lock{Client: "c", Owner: "o", End: 10, Exclusive: true}
	kept := func() (by uint64) {
		s.View(func(v *View) error { by = v.KeptBy(i.Ino); return nil })
		return by
	}
	var a, z LockTaken
	do(one.ID, "lock", &TakeLock{Ino: i.Ino, Lock: lock, Keep: true}, &a)
	if a.Kept == 0 || len(a.Locks) != 1 || kept() != one.ID {
		t.Fatalf("not kept: %+v", a)
	}
	// The usual way isn't for who keeps them: it would be forgotten.
	if r := do(one.ID, "unlock", &DropLock{Ino: i.Ino, Lock: lock}, nil); CodeOf(r.Err) != Invalid {
		t.Errorf("an unlock the usual way came to %v", r.Err)
	}
	do(two.ID, "lock-give", &GiveLocks{Ino: i.Ino, Kept: a.Kept}, nil)
	if kept() != one.ID {
		t.Error("another session gave them back")
	}
	do(one.ID, "lock-give", &GiveLocks{Ino: i.Ino, Kept: a.Kept}, nil)
	if kept() != 0 {
		t.Error("still kept")
	}
	do(one.ID, "lock", &TakeLock{Ino: i.Ino, Lock: lock, Keep: true}, &z)
	do(one.ID, "lock-give", &GiveLocks{Ino: i.Ino, Kept: a.Kept}, nil) // the first, once more
	if kept() != one.ID {
		t.Error("a request from the time before gave them back")
	}
	do(one.ID, "lock-give", &GiveLocks{Ino: i.Ino, Kept: z.Kept, Locks: []Lock{lock}}, nil)
	do(two.ID, "lock", &TakeLock{Ino: i.Ino, Lock: lock, Keep: true}, nil)
	if r := do(two.ID, "lock", &TakeLock{Ino: i.Ino, Lock: lock}, nil); r.Err == nil || r.Err.Code != Locked || r.Err.Lock.Session != one.ID {
		t.Errorf("another session's lock came to %v", r.Err)
	}
}
