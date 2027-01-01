package watch

import (
	"context"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

func sure(context.Context) error { return nil }

func poll(t *testing.T, h *Hub, r *meta.Watch) *meta.Watched {
	t.Helper()
	w, err := h.Poll(t.Context(), r, sure)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// Who has a lease from one hub hears from the next all it hadn't heard and what
// comes, and keeps what it holds.
func TestPass(t *testing.T) {
	old, next := NewHub(nil), NewHub(nil)
	id := poll(t, old, &meta.Watch{}).ID
	if !old.Hold(t.Context(), id, 7, 70) {
		t.Fatal("no hold")
	}
	old.Publish([]meta.Touched{{Index: 5, Keys: [][]byte{[]byte("a")}}})
	next.Adopt(old.Freeze(), 5)

	if _, err := old.Poll(t.Context(), &meta.Watch{ID: id}, sure); meta.CodeOf(err) != meta.NotActive {
		t.Fatalf("the old one still answers: %v", err)
	}
	if _, err := old.Poll(t.Context(), &meta.Watch{}, sure); meta.CodeOf(err) != meta.NotActive {
		t.Fatalf("the old one takes in others: %v", err)
	}
	next.Publish([]meta.Touched{{Index: 6, Keys: [][]byte{[]byte("b")}}})
	w := poll(t, next, &meta.Watch{ID: id})
	if len(w.Touched) != 2 || !w.Granted {
		t.Fatalf("got %+v", w)
	}
	poll(t, next, &meta.Watch{ID: id, Ack: 6})
	if n := next.Behind(); n != 0 {
		t.Fatalf("%d are behind", n)
	}
	// Another can't claim or get the folder.
	if o := poll(t, next, &meta.Watch{Holds: []meta.Held{{Dir: 7, Tag: 71}}}); len(o.Held) > 0 {
		t.Fatal("somebody else claimed what is held")
	} else if next.Hold(t.Context(), o.ID, 7, 72) {
		t.Fatal("a folder is held twice")
	}
	poll(t, next, &meta.Watch{ID: id, Release: []uint64{70}, Quick: true})
	if len(next.holds) != 0 {
		t.Fatal("it wasn't given back")
	}
}

// One that never comes back keeps what it holds, and locks that its session lost
// before it knew, until its lease is over, not less.
func TestPassSilent(t *testing.T) {
	old, next := NewHub(nil), NewHub(nil)
	came := time.Now()
	id := poll(t, old, &meta.Watch{}).ID
	if !old.Hold(t.Context(), id, 7, 70) {
		t.Fatal("no hold")
	}
	old.session(id, 9)
	old.Publish([]meta.Touched{{Index: 1, Ended: 9, Keys: [][]byte{append([]byte("l"), 0, 0, 0, 0, 0, 0, 0, 8)}}})
	next.Adopt(old.Freeze(), 1)
	owes := func() bool {
		next.mu.Lock()
		defer next.mu.Unlock()
		return next.owes(8, Now())
	}
	if !owes() {
		t.Fatal("it isn't known that it may still give out locks")
	}
	if had, err := next.recall(t.Context(), map[uint64]bool{7: true}, 0); !had || err != nil {
		t.Fatal(had, err)
	}
	if d := time.Since(came); d < Lease {
		t.Fatalf("only %v were waited", d)
	}
	if owes() {
		t.Fatal("its lease is over")
	}
}
