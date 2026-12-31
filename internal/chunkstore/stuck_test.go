package chunkstore

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// Nobody waits for a disk that hangs, and it is used again when it answers.
func TestStuck(t *testing.T) {
	hang := make(chan struct{})
	var hangs atomic.Bool
	st, err := Open(t.TempDir(), Options{FlushEvery: time.Second, MinFree: 1, Slow: 50 * time.Millisecond, write: func() {
		if hangs.Load() {
			<-hang
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	put := func(s string) error { _, err := st.Put(Sum([]byte(s)), []byte(s)); return err }
	if err := put("before"); err != nil || st.Stuck() {
		t.Fatal(err, st.Stuck())
	}
	hangs.Store(true)
	began := time.Now()
	for _, s := range []string{"first", "second"} {
		if err := put(s); !errors.Is(err, ErrStuck) || !st.Stuck() {
			t.Fatal(err, st.Stuck())
		}
	}
	if b, err := st.Get(Sum([]byte("before"))); err != nil || string(b) != "before" {
		t.Error("reading meanwhile:", err)
	}
	if d := time.Since(began); d > time.Second {
		t.Error("it took", d)
	}
	hangs.Store(false)
	close(hang)
	if err := put("after"); err != nil || st.Stuck() {
		t.Error(err, st.Stuck())
	}
}
