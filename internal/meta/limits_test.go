package meta

import (
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// A session's answers are kept until its client has them, and no more than a
// client that keeps to the rules can need. Nothing it asks for makes the masters
// go through more either.
func TestAnswersAreLimited(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := &held{T: t, s: s}
	h.must(0, "init", &Init{ChunkSize: 1 << 20, Timing: Timing{Session: 1 << 40}}, nil)
	var b Bucket
	h.must(0, "bucket-create", &CreateBucket{Name: "files", Copies: 1}, &b)
	var ses Session
	h.must(0, "session-open", &OpenSession{Gateway: "g", Kind: "mount"}, &ses)
	ask := func(name string, seq, done uint64) *Error {
		t.Helper()
		h.index++
		c := NewCommand("make", &Make{Parent: b.Root, Name: name, Kind: File})
		c.Now, c.Session, c.Seq, c.Done = int64(h.index), ses.ID, seq, done
		r, err := s.Apply([]mlog.Entry{{Index: h.index, Epoch: 1, Data: Encode(c)}})
		if err != nil {
			t.Fatal(err)
		}
		return r[0].(*Reply).Err
	}
	kept := func() (n int) {
		s.View(func(v *View) error {
			v.t.scan(key(kAnswer, be8(ses.ID)), nil, false, func(_, _ []byte) bool { n++; return true })
			return nil
		})
		return n
	}
	// The first has no answer yet, however many come after it.
	if err := ask("a", 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := ask("b", MaxAnswers, 0); err != nil {
		t.Fatal("the last that fits:", err)
	}
	if err := ask("a", 1, 0); err != nil {
		t.Fatal("asked again it isn't answered as before:", err)
	}
	if err := ask("c", MaxAnswers+1, 0); err == nil || kept() != 2 {
		t.Fatalf("there is no end to it: %v, %d answers", err, kept())
	}
	if err := ask("c", MaxAnswers+1, 1); err != nil {
		t.Fatal("it isn't let on once an answer has arrived:", err)
	}
	if n := kept(); n != 2 {
		t.Fatalf("%d answers are kept, not 2", n)
	}
	// One that makes up numbers: this returns at once, or never.
	if err := ask("d", 1<<62, 1<<62-1); err != nil {
		t.Fatal(err)
	}
	if n := kept(); n != 1 {
		t.Fatalf("%d answers are kept, not 1", n)
	}
}

// What clients make up and the masters keep, or have as a key, has an end.
func TestLongNames(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := &held{T: t, s: s}
	h.must(0, "init", &Init{ChunkSize: 1 << 20, Timing: Timing{Session: 1 << 40}}, nil)
	h.must(0, "bucket-create", &CreateBucket{Name: "files", Copies: 1}, nil)
	fits, long := strings.Repeat("x", 128), strings.Repeat("x", 129)
	for _, n := range []string{fits, long} {
		want := OK
		if n == long {
			want = Invalid
		}
		if err := h.apply(0, "upload-start", &StartUpload{ID: n, Bucket: "files", Path: "x"}, nil); errCode(err) != want {
			t.Errorf("an upload id of %d bytes: %v", len(n), err)
		}
		if err := h.apply(0, "put-object", &PutObject{Bucket: "files", Path: "y", ETag: n}, nil); errCode(err) != want {
			t.Errorf("an ETag of %d bytes: %v", len(n), err)
		}
		var i Inode
		h.must(0, "build", &Build{Bucket: "files"}, &i)
		if err := h.apply(0, "upload-part", &PutPart{Upload: fits, Part: Part{N: 1, Ino: i.Ino, ETag: n}}, nil); len(n) == 129 && errCode(err) != want {
			t.Errorf("a part's ETag of %d bytes: %v", len(n), err)
		}
	}
}

func errCode(e *Error) Code {
	if e == nil {
		return OK
	}
	return e.Code
}
