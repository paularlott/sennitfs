package meta

import (
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// What others may still hold from after the copy means nothing in a state that
// was rescued: sessions, uploads, numbers.
func TestRescue(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := mlog.Position{Epoch: 64}
	do := func(c *Command) *Reply {
		t.Helper()
		at.Index++
		c.Now = int64(at.Index)
		r, err := s.Apply([]mlog.Entry{{Index: at.Index, Epoch: at.Epoch, Data: Encode(c)}})
		if err != nil {
			t.Fatal(err)
		}
		return r[0].(*Reply)
	}
	must := func(op string, body, out any) {
		t.Helper()
		r := do(NewCommand(op, body))
		if r.Err != nil {
			t.Fatal(op, r.Err)
		}
		if out != nil {
			if err := Decode(r.Body, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	receipts := func(h Hash, stamp byte) (l []Receipt) {
		for _, s := range []string{"s1", "s2"} {
			l = append(l, Receipt{Hash: h, Copy: Copy{Server: s, Disk: s, Stamp: Stamp{stamp, s[1]}}})
		}
		return l
	}
	object := func(path string, h Hash, ticket int64) *PutObject {
		return &PutObject{Bucket: "files", Path: path, Pieces: []Piece{{Hash: h, Size: 10}}, Size: 10, Receipts: receipts(h, h[0]), Ticket: ticket}
	}
	long := int64(1 << 40)
	must("init", &Init{ChunkSize: 1 << 20, Timing: Timing{long, long, long, long, long}}, nil)
	for _, id := range []string{"s1", "s2"} {
		must("server-put", &PutServer{Server{ID: id, Machine: id, Disks: []Disk{{ID: id}}, Instance: "running"}}, nil)
	}
	var b Bucket
	must("bucket-create", &CreateBucket{Name: "files", Copies: 2}, &b)
	var old Session
	must("session-open", &OpenSession{Gateway: "g", Kind: "test"}, &old)
	must("put-object", object("a", Hash{1}, 1), nil)
	var i Inode
	must("build", &Build{Bucket: "files"}, &i)
	must("patch", &Patch{Ino: i.Ino, Swaps: []Swap{{New: Hash{2}, Size: 10}}, Receipts: receipts(Hash{2}, 2), Ticket: 1, GrowTo: 10}, nil)
	must("patch", &Patch{Ino: i.Ino, Swaps: []Swap{{Old: Hash{2}}}, Ticket: 1}, nil) // nothing uses it now

	// A changed part on a file's content, and one that is all there is.
	add := func(ino uint64, h byte) {
		must("patch", &Patch{Ino: ino, Adds: []Add{{Off: 2, Len: 3, Size: 3, Hash: Hash{h}}}, Receipts: receipts(Hash{h}, h), Ticket: 1, GrowTo: 10}, nil)
	}
	var layered, only Inode
	must("put-object", object("layered", Hash{5}, 1), &layered)
	add(layered.Ino, 6)
	must("make", &Make{Parent: b.Root, Name: "only", Kind: File, Mode: 0600}, &only)
	add(only.Ino, 7)

	before := at
	at, hs, err := s.Rescue(1000, 77, "m2", "there:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, set, err := s.Set(); err != nil || !strings.Contains(string(set), "there:1") || strings.Contains(string(set), "m1") || hs.Promised != at.Epoch {
		t.Errorf("masters are %s, %+v, %v", set, hs, err)
	}
	if at.Index < before.Index+1<<30 || at.Epoch < before.Epoch+1<<30 || at != s.Applied() {
		t.Errorf("at %v after %v", at, before)
	}
	c := NewCommand("session-renew", &RenewSession{ID: old.ID})
	c.Session, c.Seq = old.ID, 1
	if r := do(c); r.Err == nil || r.Err.Code != NoSession {
		t.Error("an old session goes on:", r.Err)
	}
	if r := do(NewCommand("put-object", object("b", Hash{3}, 999))); r.Err == nil || r.Err.Code != NeedChunks {
		t.Error("an upload from before the rescue counts:", r.Err)
	}
	must("put-object", object("b", Hash{3}, 1000), nil)
	var now Session
	must("session-open", &OpenSession{Gateway: "h", Kind: "test"}, &now)
	if now.ID < old.ID+1<<20 {
		t.Errorf("session %d after %d", now.ID, old.ID)
	}
	if err := s.View(func(v *View) error {
		if p := v.Check(); len(p) > 0 {
			t.Error(p)
		}
		if _, ok := v.Chunk(Hash{2}); ok {
			t.Error("an unused chunk is still known, and will be deleted")
		}
		for _, x := range v.Servers() {
			if x.Instance != "" {
				t.Error("a chunk server counts as compared with the records")
			}
		}
		if x := v.Info(); x.Rescued != 1000 || x.CopyAt != 77 {
			t.Errorf("%+v", x)
		}
		for h, want := range map[byte]string{1: "files/a", 5: "files/layered", 6: "files/layered", 7: "files/only"} {
			paths, n := v.Damaged(func(c Copy) bool { return c.Stamp[0] != h }, 5)
			if n != 1 || len(paths) != 1 || paths[0] != want {
				t.Errorf("without chunk %d: %q, %d", h, paths, n)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
