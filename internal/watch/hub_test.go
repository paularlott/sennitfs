package watch

import (
	"context"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// many are changes up to an index, one key more in all than are kept for one
// watcher.
func many(last uint64) []meta.Touched {
	var l []meta.Touched
	for n := range uint64(101) {
		x := meta.Touched{Index: last - 100 + n}
		for range most/100 + 1 {
			x.Keys = append(x.Keys, []byte("k"))
		}
		l = append(l, x)
	}
	return l
}

func waits(t *testing.T, h *Hub, index uint64) bool {
	t.Helper()
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	return h.Wait(short, index, 0) != nil
}

// Told to forget everything, because it is too far behind, a watcher is still
// waited for until it says that it has: for the oldest change it hadn't heard
// of as for the newest, however many more come meanwhile.
func TestTooFarBehind(t *testing.T) {
	h := NewHub(nil)
	id := poll(t, h, &meta.Watch{}).ID
	h.Publish([]meta.Touched{{Index: 5, Keys: [][]byte{[]byte("a")}}, {Index: 6, Keys: [][]byte{[]byte("b")}}})
	if !waits(t, h, 5) || waits(t, h, 4) {
		t.Fatal("it isn't waited for as it should be, before anything")
	}
	for _, last := range []uint64{1000, 2000, 3000} {
		h.Publish(many(last))
		if w := h.m[id]; len(w.pending) != 1 || !w.pending[0].All || w.pending[0].Index != last || w.keys != 0 {
			t.Fatalf("%d are kept", len(w.pending))
		}
		h.Publish([]meta.Touched{{Index: last + 1, Keys: [][]byte{[]byte("c")}}})
		for _, i := range []uint64{5, 6, last - 1, last, last + 1} {
			if !waits(t, h, i) {
				t.Fatalf("after %d, change %d was acknowledged before the watcher forgot", last, i)
			}
		}
		if waits(t, h, 4) {
			t.Fatal("what it knew before is waited for")
		}
	}
	// What it answers now is about the reports from before. It hasn't been told
	// to forget everything, so it is to be told that yet.
	w := poll(t, h, &meta.Watch{ID: id, Ack: 5})
	if len(w.Touched) != 2 || !w.Touched[0].All || w.Touched[0].Index != 3000 {
		t.Fatalf("got %+v", w.Touched)
	}
	if waits(t, h, 5) || !waits(t, h, 6) || !waits(t, h, 3000) {
		t.Fatal("it is waited for as if it had said something else")
	}
	poll(t, h, &meta.Watch{ID: id, Ack: 3000})
	if waits(t, h, 3000) || !waits(t, h, 3001) {
		t.Fatal("it forgot everything up to 3000, and not what came after")
	}
	poll(t, h, &meta.Watch{ID: id, Ack: 3001})
	if waits(t, h, 3001) {
		t.Fatal("it knows of all, and is waited for")
	}
}

// The same when another master takes over, whether it was too far behind before
// or only for being passed on.
func TestPassTooFarBehind(t *testing.T) {
	for name, l := range map[string][]meta.Touched{"before": many(1000), "for passing on": many(1000)[:20]} {
		old, next := NewHub(nil), NewHub(nil)
		id := poll(t, old, &meta.Watch{}).ID
		old.Publish([]meta.Touched{{Index: 5, Keys: [][]byte{[]byte("a")}}})
		old.Publish(l)
		last := old.Last()
		next.Adopt(old.Freeze(), last)
		next.Publish([]meta.Touched{{Index: last + 1, Keys: [][]byte{[]byte("b")}}})
		for _, i := range []uint64{5, last, last + 1} {
			if !waits(t, next, i) {
				t.Fatalf("%s: change %d was acknowledged before the watcher forgot", name, i)
			}
		}
		poll(t, next, &meta.Watch{ID: id, Ack: last})
		if waits(t, next, last) || !waits(t, next, last+1) {
			t.Fatal(name, "it is waited for as if it had said something else")
		}
	}
}
