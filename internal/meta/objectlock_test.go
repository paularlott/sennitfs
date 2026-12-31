package meta

import (
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// No command there is deletes or changes a locked version, however it is asked.
func TestLockedByAnyWay(t *testing.T) {
	for _, l := range []ObjectLock{{Retention: Retention{Compliance, int64(24 * time.Hour)}}, {Retention: Retention{Governance, int64(24 * time.Hour)}}, {Hold: true}} {
		x := newVersState(t, 1, true)
		if l.Mode != 0 {
			l.Until += x.now()
		}
		start := x.ahead
		var ses Session
		x.must("session-open", &OpenSession{Gateway: "g", Kind: "mount"}, &ses)
		x.must("make", &Make{Parent: x.b.Root, Name: "free", Kind: File, Mode: 0644}, nil)
		x.path("free").cur = &aver{null: true}
		x.put("d/k", &PutObject{Lock: &l})
		x.put("up/d/k", &PutObject{Lock: &l})
		i, d := x.ino("d/k")
		free, _ := x.ino("free")
		x.must("make", &Make{Parent: x.b.Root, Name: "empty", Kind: Dir}, nil)
		h, rec := x.stored(200)
		ticket := x.now()
		mode, size := uint32(0600), uint64(3)
		had := Hash{x.path("d/k").cur.hash}
		try := func(want Code, op string, body any) {
			t.Helper()
			if c := x.do(op, body, nil); c != want {
				t.Errorf("%+v: %s %+v: %q, not %q", l, op, body, c, want)
			}
		}
		way := func() {
			t.Helper()
			try(Retained, "patch", &Patch{Ino: i.Ino, Swaps: []Swap{{Old: had, New: h, Size: 10}}, Receipts: rec, Ticket: ticket})
			try(Retained, "patch", &Patch{Ino: i.Ino, Adds: []Add{{Layer: Layer{Len: 10, Size: 10, Hash: h}}}, Receipts: rec, Ticket: ticket})
			try(Retained, "patch", &Patch{Ino: i.Ino, GrowTo: 50})
			try(Retained, "truncate", &Truncate{Ino: i.Ino, Size: size * 1000})
			try(Retained, "truncate", &Truncate{Ino: i.Ino, Size: 0})
			try(Retained, "setattr", &SetAttr{Ino: i.Ino, Attrs: Attrs{Mode: &mode}})
			try(Retained, "remove", &Remove{Parent: d.Ino, Name: "k"})
			try(Retained, "rename", &Rename{FromParent: d.Ino, FromName: "k", ToParent: x.b.Root, ToName: "z"})
			try(Retained, "rename", &Rename{FromParent: x.b.Root, FromName: "free", ToParent: d.Ino, ToName: "k"})
			try(Retained, "rename", &Rename{FromParent: x.b.Root, FromName: "d", ToParent: x.b.Root, ToName: "z"})
			try(Retained, "rename", &Rename{FromParent: x.b.Root, FromName: "up", ToParent: x.b.Root, ToName: "z"}) // further below
			try(NotEmpty, "rename", &Rename{FromParent: x.b.Root, FromName: "empty", ToParent: x.b.Root, ToName: "d"})
			try(Retained, "link", &Link{Ino: i.Ino, Parent: x.b.Root, Name: "z"})
			try(Retained, "make", &Make{Parent: d.Ino, Name: "k", Kind: File, Replace: i.Ino})
			try(Retained, "put-object", &PutObject{Bucket: "demo", Path: "k", Parent: d.Ino, Replace: i.Ino, Pieces: []Piece{{Hash: h, Size: 10}}, Size: 10, Receipts: rec, Ticket: ticket})
			try(Retained, "remove-object", &RemoveObject{Bucket: "demo", Path: "d/k", Version: i.VersionID()})
			try(NotEmpty, "bucket-delete", &DeleteBucket{Name: "demo"})
			try(OK, "discard", &Discard{Ino: i.Ino})
			try(OK, "purge", &Purge{Ino: i.Ino})
			var inos FirstIno
			x.must("inos", &Inos{Count: 1}, &inos)
			var copied Copied
			x.must("copy", &CopyFiles{Items: []CopyItem{{Ino: inos.First, Parent: d.Ino, Name: "k", From: free.Ino, Replace: i.Ino}, {Ino: i.Ino, Attrs: &Attrs{Mode: &mode}}}}, &copied)
			if len(copied.Not) != 2 || copied.Not[0].Code != Retained || copied.Not[1].Code != Retained {
				t.Errorf("copied over it: %+v", copied)
			}
			var codes []Code
			x.must("remove-many", &RemoveMany{Items: []Remove{{Parent: d.Ino, Name: "k"}, {Parent: x.b.Root, Name: "none"}}}, &codes)
			if len(codes) != 2 || codes[0] != Retained || codes[1] != NoEntry {
				t.Errorf("removed with others: %q", codes)
			}
			if l.Mode == Compliance || l.Hold {
				try(Retained, "remove-object", &RemoveObject{Bucket: "demo", Path: "d/k", Version: i.VersionID(), Bypass: true})
			}
			if l.Mode != 0 {
				try(Retained, "mark-object", &MarkObject{Bucket: "demo", Path: "d/k", Retain: &Retention{l.Mode, l.Until - 1}})
				try(Retained, "mark-object", &MarkObject{Bucket: "demo", Path: "d/k", Retain: &Retention{}})
			}
			// The bucket's own switches don't end one either.
			off := Suspended
			try(Retained, "bucket-objects", &SetObjects{Bucket: "demo", Versioning: &off})
			try(OK, "bucket-objects", &SetObjects{Bucket: "demo", Lock: &LockRule{}})
			x.compare()
		}
		way()
		x.inSession(ses.ID, Retained, "journal-open", &OpenJournal{Ino: i.Ino, ID: JournalID{1}, Servers: []string{"s1"}})
		// A clock that goes back or stands still changes nothing: the log's doesn't.
		x.ahead = start - time.Hour
		way()
		x.ahead = start

		// As an older version neither is anything possible.
		x.put("d/k", &PutObject{})
		x.must("versions-drop", &DropVersions{Bucket: "demo"}, nil)
		x.compare()
		for op, body := range map[string]any{
			"patch":    &Patch{Ino: i.Ino, GrowTo: 50},
			"truncate": &Truncate{Ino: i.Ino},
			"setattr":  &SetAttr{Ino: i.Ino, Attrs: Attrs{Mode: &mode}},
			"link":     &Link{Ino: i.Ino, Parent: x.b.Root, Name: "z"},
		} {
			try(Stale, op, body)
		}
		// When its time is over, or the hold, it goes.
		x.ahead = start + 48*time.Hour
		if no := false; l.Hold {
			x.must("mark-object", &MarkObject{Bucket: "demo", Path: "d/k", Version: i.VersionID(), Hold: &no}, nil)
			x.must("mark-object", &MarkObject{Bucket: "demo", Path: "up/d/k", Hold: &no}, nil)
		}
		x.must("versions-drop", &DropVersions{Bucket: "demo"}, nil)
		x.must("remove", &Remove{Parent: d.Ino, Name: "k"}, nil)
		x.check()
		x.view(func(v *View) {
			if _, err := v.Inode(i.Ino); err == nil {
				if i, _ := v.t.inode(i.Ino); i.Unlinked != Removed {
					t.Errorf("still there: %+v", i)
				}
			}
		})
		x.same()
	}
}

func TestLockRules(t *testing.T) {
	x := newVersState(t, 1, false)
	for _, l := range []*LockRule{{Mode: 1}, {Days: 1}, {Mode: 3, Days: 1}, {Mode: 1, Days: 1, Years: 1}, {Mode: 1, Days: MaxLockDays + 1}, {Mode: 1, Years: MaxLockYears + 1}} {
		if c := x.do("bucket-objects", &SetObjects{Bucket: "demo", Lock: l}, nil); c != Invalid {
			t.Errorf("%+v: %q", l, c)
		}
	}
	later := x.now() + int64(time.Hour)
	x.put("k", &PutObject{})
	if c := x.do("mark-object", &MarkObject{Bucket: "demo", Path: "k", Retain: &Retention{Governance, later}}, nil); c != Invalid {
		t.Errorf("locked in a bucket that isn't for it: %q", c)
	}
	h, rec := x.stored(9)
	if c := x.do("put-object", &PutObject{Bucket: "demo", Path: "l", Lock: &ObjectLock{Hold: true}, Pieces: []Piece{{Hash: h, Size: 10}}, Size: 10, Receipts: rec, Ticket: x.now()}, nil); c != Invalid {
		t.Errorf("put locked in a bucket that isn't for it: %q", c)
	}
	var b Bucket
	x.must("bucket-create", &CreateBucket{Name: "locks", Copies: 1, Lock: true}, &b)
	if b.Versioning != Versioned || b.Lock == nil {
		t.Errorf("%+v", b)
	}
	// Where versions were never kept, nothing of all this is there.
	x.must("bucket-create", &CreateBucket{Name: "plain", Copies: 1}, &b)
	if off := Suspended; x.do("bucket-objects", &SetObjects{Bucket: "plain", Versioning: &off}, nil) != Invalid {
		t.Error("suspended what never was")
	}
	var i Inode
	x.must("put-object", &PutObject{Bucket: "plain", Path: "k", Pieces: []Piece{{Hash: h, Size: 10}}, Size: 10, Receipts: rec, Ticket: x.now()}, &i)
	if i.Ver != 0 || i.Tags != nil || i.Lock != nil {
		t.Errorf("%+v", i)
	}
}

// Old versions count for the quota.
func TestVersionsQuota(t *testing.T) {
	x := newVersState(t, 1, false)
	q := uint64(25) // two files of 10
	x.must("bucket-update", &UpdateBucket{Name: "demo", Quota: &q}, nil)
	x.put("k", &PutObject{})
	x.put("k", &PutObject{})
	if c := x.put("k", &PutObject{}); c != Quota {
		t.Fatalf("a third version: %q", c)
	}
	x.delete("k")
	if c := x.put("k", &PutObject{}); c != Quota {
		t.Fatalf("after a delete marker: %q", c)
	}
	x.must("versions-drop", &DropVersions{Bucket: "demo"}, nil)
	x.path("k").old = nil
	x.put("k", &PutObject{})
	x.compare()
	x.view(func(v *View) {
		if b, _ := v.Bucket("demo"); b.Files != 1 || b.Bytes != 10 || b.OldVersions != 0 || b.OldBytes != 0 {
			t.Errorf("%+v", b)
		}
	})
}

// inSession makes a command of a session, whose first it is.
func (x *snapState) inSession(id uint64, want Code, op string, body any) {
	x.t.Helper()
	x.at++
	c := NewCommand(op, body)
	c.Now, c.Session, c.Seq = x.now(), id, 1
	x.log = append(x.log, mlog.Entry{Index: x.at, Epoch: 64, Data: Encode(c)})
	r, err := x.s.Apply(x.log[len(x.log)-1:])
	if err != nil {
		x.t.Fatal(err)
	}
	var got Code
	if e := r[0].(*Reply).Err; e != nil {
		got = e.Code
	}
	if got != want {
		x.t.Errorf("%s: %q, not %q", op, got, want)
	}
}
