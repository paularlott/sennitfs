package chunkd

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// A journal is found on whichever disk it is, and nothing of it stays there.
func TestJournalsOnDisks(t *testing.T) {
	c := config(t)
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mux := http.NewServeMux()
	s.Register(mux)
	send := func(method, path string, body []byte, out any) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		if out != nil {
			if err := meta.Decode(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	ask := func(r wire.Journals) (a wire.JournalAnswer) {
		t.Helper()
		send("POST", "/journals", meta.Encode(&r), &a)
		return a
	}
	left := func(want int) (used int) {
		t.Helper()
		n := 0
		for _, d := range c.Disks {
			l, _ := filepath.Glob(filepath.Join(journalsIn(d), "*"))
			if n += len(l); len(l) > 0 {
				used++
			}
		}
		if n != want {
			t.Errorf("%d journals, not %d", n, want)
		}
		return used
	}
	var ids []meta.JournalID
	for n := range 30 {
		id := meta.NewJournalID()
		ids = append(ids, id)
		ask(wire.Journals{Do: "create", ID: id})
		send("PUT", fmt.Sprintf("/chunk/journal/%s/1/0", id), fmt.Append(nil, "change ", n), nil)
	}
	if left(30) != len(c.Disks) {
		t.Error("not all disks are used")
	}
	for n, id := range ids {
		if a := ask(wire.Journals{Do: "seal", ID: id}); a.State.Last != 1 {
			t.Errorf("sealed: %+v", a.State)
		}
		if a := ask(wire.Journals{Do: "read", ID: id}); len(a.Changes) != 1 || string(a.Changes[0].Body) != fmt.Sprint("change ", n) {
			t.Errorf("read: %+v", a.Changes)
		}
		ask(wire.Journals{Do: "drop", ID: id})
		ask(wire.Journals{Do: "drop", ID: id})
	}
	left(0)
}
