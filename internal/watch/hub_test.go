package watch

import (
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

func has(l []meta.Touched, key string) bool {
	for _, x := range l {
		if x.All {
			return true
		}
		for _, k := range x.Keys {
			if string(k) == key {
				return true
			}
		}
	}
	return false
}

// Nobody waits for a watcher that doesn't ask any more, and it isn't kept more
// for than there is to be. When it asks again it is told to forget everything.
func TestTooFarBehind(t *testing.T) {
	h := NewHub(nil)
	id := poll(t, h, &meta.Watch{}).ID
	h.Publish([]meta.Touched{{Index: 5, Keys: [][]byte{[]byte("a")}}, {Index: 6, Keys: [][]byte{[]byte("b")}}})
	if l := h.News(id); !has(l, "a") || !has(l, "b") {
		t.Fatalf("news is %+v", l)
	}
	for _, last := range []uint64{1000, 2000, 3000} {
		h.Publish(many(last))
		if w := h.m[id]; len(w.pending) != 1 || !w.pending[0].All || w.pending[0].Index != last || w.keys != 0 {
			t.Fatalf("%d are kept", len(w.pending))
		}
		h.Publish([]meta.Touched{{Index: last + 1, Keys: [][]byte{[]byte("c")}}})
	}
	// What it answers now is about the reports from before. It hasn't been told
	// to forget everything, so it is to be told that yet.
	w := poll(t, h, &meta.Watch{ID: id, Ack: 5})
	if len(w.Touched) != 2 || !w.Touched[0].All || w.Touched[0].Index != 3000 || !has(w.Touched[1:], "c") {
		t.Fatalf("got %+v", w.Touched)
	}
	if w := poll(t, h, &meta.Watch{ID: id, Ack: 3000}); len(w.Touched) != 1 || w.Touched[0].All || w.Touched[0].Index != 3001 {
		t.Fatalf("got %+v", w.Touched)
	}
	if w := poll(t, h, &meta.Watch{ID: id, Ack: 3001}); len(w.Touched) != 0 || len(h.News(id)) != 0 {
		t.Fatalf("it knows of all, and got %+v", w.Touched)
	}
}

// With many watchers each is told at once of the first change, and then of
// several together. What somebody waits for comes at once all the same.
func TestGathers(t *testing.T) {
	h := NewHub(nil)
	id := poll(t, h, &meta.Watch{}).ID
	for range 999 {
		poll(t, h, &meta.Watch{})
	}
	ack, index := uint64(0), uint64(0)
	next := func() time.Duration {
		begun := Now()
		w := poll(t, h, &meta.Watch{ID: id, Ack: ack})
		if n := len(w.Touched); n > 0 {
			ack = w.Touched[n-1].Index
		}
		return Now() - begun
	}
	publish := func() {
		index++
		h.Publish([]meta.Touched{{Index: index, Keys: [][]byte{[]byte("a")}}})
	}
	time.Sleep(slowest)
	publish()
	if d := next(); d > slowest/2 || ack != 1 {
		t.Errorf("the first came after %v", d)
	}
	publish()
	time.AfterFunc(slowest/4, publish)
	if d := next(); d < slowest/2 || ack != 3 {
		t.Errorf("up to %d after %v", ack, d)
	}
	publish()
	time.AfterFunc(slowest/10, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.m[id].hurry()
	})
	if d := next(); d > slowest*3/4 {
		t.Errorf("what was wanted came after %v", d)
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
		w := poll(t, next, &meta.Watch{ID: id})
		if n := len(w.Touched); n != 2 || !w.Touched[0].All || w.Touched[0].Index != last || !has(w.Touched[1:], "b") {
			t.Fatalf("%s: got %+v", name, w.Touched)
		}
		if w := poll(t, next, &meta.Watch{ID: id, Ack: last}); len(w.Touched) != 1 || w.Touched[0].All {
			t.Fatalf("%s: got %+v", name, w.Touched)
		}
	}
}
