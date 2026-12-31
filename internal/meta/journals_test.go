package meta

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// Nothing shows or changes a file that has a journal, but what is by it.
func TestJournalRules(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := uint64(0)
	do := func(session uint64, op string, body, out any) Code {
		t.Helper()
		at++
		c := NewCommand(op, body)
		c.Now, c.Session, c.Seq = int64(at), session, at
		r, err := s.Apply([]mlog.Entry{{Index: at, Epoch: 64, Data: Encode(c)}})
		if err != nil {
			t.Fatal(err)
		}
		x := r[0].(*Reply)
		if x.Err != nil {
			return x.Err.Code
		}
		if out != nil {
			if err := Decode(x.Body, out); err != nil {
				t.Fatal(err)
			}
		}
		return OK
	}
	want := func(what string, got, want Code) {
		t.Helper()
		if got != want {
			t.Errorf("%s came to %q, not %q", what, got, want)
		}
	}
	do(0, "init", &Init{ChunkSize: 4096}, nil)
	do(0, "server-put", &PutServer{Server: Server{ID: "s1", Machine: "m", Addr: "a"}}, nil)
	var b Bucket
	do(0, "bucket-create", &CreateBucket{Name: "demo", Copies: 1}, &b)
	var d, e, f, g Inode
	do(0, "make", &Make{Parent: b.Root, Name: "d", Kind: Dir, Mode: 0755}, &d)
	do(0, "make", &Make{Parent: b.Root, Name: "e", Kind: Dir, Mode: 0755}, &e)
	do(0, "make", &Make{Parent: d.Ino, Name: "f", Kind: File}, &f)
	do(0, "make", &Make{Parent: d.Ino, Name: "g", Kind: File}, &g)
	var one, two Session
	do(0, "session-open", &OpenSession{Gateway: "one"}, &one)
	do(0, "session-open", &OpenSession{Gateway: "two"}, &two)
	id, other := NewJournalID(), NewJournalID()
	open := &OpenJournal{Ino: f.Ino, ID: id, Servers: []string{"s1"}}
	want("one without a session", do(0, "journal-open", open, nil), Invalid)
	var o JournalOpened
	touched := map[string]bool{}
	s.OnChange = func(l []Touched) {
		clear(touched)
		for _, x := range l {
			for _, k := range x.Keys {
				touched[string(k)] = true
			}
		}
	}
	inode, own := string(key(kInode, be8(f.Ino))), string(journalKey(f.Ino))
	want("opening", do(one.ID, "journal-open", open, &o), OK)
	if !touched[inode] {
		t.Error("others aren't told to forget the file")
	}
	if o.ID != id || len(o.Servers) != 1 || o.Servers[0].Addr != "a" {
		t.Errorf("opened: %+v", o)
	}
	size := func(n uint64, by *ByJournal) *Patch { return &Patch{Ino: f.Ino, GrowTo: n, By: by} }
	mode := uint32(0600)
	for what, c := range map[string]Code{
		"another one":       do(one.ID, "journal-open", &OpenJournal{Ino: f.Ino, ID: other, Servers: []string{"s1"}}, nil),
		"a write":           do(two.ID, "patch", size(10, nil), nil),
		"its owner's write": do(one.ID, "patch", size(10, nil), nil),
		"cutting":           do(one.ID, "truncate", &Truncate{Ino: f.Ino, Size: 1}, nil),
		"its mode":          do(two.ID, "setattr", &SetAttr{Ino: f.Ino, Attrs: Attrs{Mode: &mode}}, nil),
		"removing":          do(two.ID, "remove", &Remove{Parent: d.Ino, Name: "f"}, nil),
		"renaming over it":  do(two.ID, "rename", &Rename{FromParent: d.Ino, FromName: "g", ToParent: d.Ino, ToName: "f"}, nil),
		"cloning above it":  do(two.ID, "clone", &Clone{From: d.Ino, Ino: e.Ino}, nil),
		"closing":           do(one.ID, "journal-close", &CloseJournal{Ino: f.Ino, ID: id}, nil),
	} {
		want(what, c, Journaled)
	}
	want("a write beside it", do(two.ID, "patch", &Patch{Ino: g.Ino, GrowTo: 10}, nil), OK)
	ask := func(q *Query, name string, body any) Code {
		t.Helper()
		q.Name, q.Body = name, Encode(body)
		a, err := s.ReadQuery(q, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if a.Err == nil {
			return OK
		}
		return a.Err.Code
	}
	see := func(q Query) map[string]Code {
		return map[string]Code{
			"looking at it": ask(&q, "inode", &QInode{Ino: f.Ino}),
			"finding it":    ask(&q, "lookup", &QLookup{Parent: d.Ino, Name: "f"}),
			"listing":       ask(&q, "readdir", &QReadDir{Ino: d.Ino, Max: 10}),
			"its path":      ask(&q, "path", &QPath{Bucket: "demo", Path: "d/f"}),
			"its pieces":    ask(&q, "pieces", &QPieces{Ino: f.Ino, Count: 10}),
			"S3's list":     ask(&q, "list", &QList{Bucket: "demo", Max: 10}),
		}
	}
	all := func(who string, l map[string]Code, c Code) {
		t.Helper()
		for what, got := range l {
			want(who+": "+what, got, c)
		}
	}
	all("another", see(Query{Session: two.ID}), Journaled)
	all("nobody", see(Query{}), Journaled)
	all("the owner", see(Query{Session: one.ID}), OK)

	want("saving by another", do(one.ID, "patch", size(10, &ByJournal{ID: other, Upto: 5}), nil), JournalGone)
	want("taking in what isn't sealed", do(0, "patch", size(10, &ByJournal{ID: id, Upto: 5, Taker: true}), nil), JournalGone)
	want("saving", do(one.ID, "patch", size(10, &ByJournal{ID: id, Upto: 5}), nil), OK)
	want("ending it unsealed", do(0, "journal-taken", &JournalTaken{Ino: f.Ino, ID: id}, nil), Invalid)
	want("the end of the session", do(0, "session-end", &EndSession{ID: one.ID}, nil), OK)
	if !touched[inode] || !touched[own] {
		t.Error("the owner isn't told that it is sealed")
	}
	all("the owner, after its session", see(Query{Session: one.ID}), Journaled)
	want("saving after it", do(two.ID, "patch", size(10, &ByJournal{ID: id, Upto: 6}), nil), JournalGone)
	var j Journal
	want("sealing", do(0, "journal-seal", &SealJournal{Ino: f.Ino, ID: id}, &j), OK)
	if !j.Sealed || j.Upto != 5 {
		t.Errorf("sealed: %+v", j)
	}
	want("saving late", do(two.ID, "patch", size(10, &ByJournal{ID: id, Upto: 7}), nil), JournalGone)
	all("the owner, sealed", see(Query{Session: one.ID}), Journaled)
	all("who takes it in", see(Query{Taking: id}), OK)
	want("the first part", do(0, "patch", size(20, &ByJournal{ID: id, Taker: true, After: 5}), nil), OK)
	want("the rest", do(0, "patch", size(20, &ByJournal{ID: id, Upto: 9, Taker: true, After: 5}), nil), OK)
	want("an older master's", do(0, "patch", size(30, &ByJournal{ID: id, Upto: 7, Taker: true, After: 5}), nil), JournalGone)
	want("the end", do(0, "journal-taken", &JournalTaken{Ino: f.Ino, ID: id}, nil), OK)
	want("the end again", do(0, "journal-taken", &JournalTaken{Ino: f.Ino, ID: id}, nil), OK)
	want("closing late", do(two.ID, "journal-close", &CloseJournal{Ino: f.Ino, ID: id}, nil), OK)
	all("another", see(Query{Session: two.ID}), OK)
	want("a write", do(two.ID, "patch", size(40, nil), nil), OK)
	s.View(func(v *View) error {
		for _, p := range v.Check() {
			t.Error(p)
		}
		return nil
	})
}
