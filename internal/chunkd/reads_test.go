package chunkd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
)

func TestReads(t *testing.T) {
	file := filepath.Join(t.TempDir(), "reads")
	a, b := chunkstore.Sum([]byte("a")), chunkstore.Sum([]byte("b"))
	l := []chunkstore.Info{{Hash: a}, {Hash: b}}
	r := newReads(file)
	r.note(a, "d1")
	if at, since := r.of(l); at != nil || since != 0 {
		t.Fatal("noted although nobody wants to know", at, since)
	}

	now := time.Now().Unix()
	r.welcome(100*time.Minute, []string{"d2"})
	r.note(a, "d1")
	at, since := r.of(l)
	if since < now || at[0] < now || at[0] > now+3*60 || at[1] != 0 {
		t.Fatal(at, since, now)
	}
	if got := r.telling(); len(got) != 0 {
		t.Error("told of a disk that isn't watched", got)
	}
	for range 5 { // one read, in parts
		r.note(b, "d2")
	}
	if got := r.telling(); len(got) != 1 || got[0] != meta.Hash(b) || len(r.telling()) != 0 {
		t.Error("told", got)
	}
	r.told[b] = time.Now().Add(-readsAgain)
	r.note(b, "d2")
	if len(r.telling()) != 1 {
		t.Error("the next read isn't told")
	}

	// After a restart it is all there, but what is too old.
	r.last[short(b)] = uint32(now - 2*3600)
	r.since = now - 5000
	r.dirty = true
	if err := r.save(); err != nil {
		t.Fatal(err)
	}
	r = newReads(file)
	r.welcome(100*time.Minute, nil)
	again, since := r.of(l)
	if since != now-5000 || again[0] != at[0] || again[1] != 0 {
		t.Error("after a restart", again, since)
	}
	// What was forgotten can't be known for a longer time.
	r.since = now - 50_000
	r.welcome(1000*time.Minute, nil)
	if _, since := r.of(l); since < now-6001 || since > now-5990 {
		t.Error("known since", since-now)
	}

	os.WriteFile(file, []byte("SENNITR1 and nonsense that is long enough"), 0600)
	if r = newReads(file); r.keep != 0 || len(r.last) != 0 || r.since != 0 {
		t.Error("read from a damaged file", r.keep, r.since, r.last)
	}
	r.welcome(time.Hour, nil)
	r.note(a, "d1")
	r.welcome(0, nil)
	if at, _ := r.of(l); at != nil {
		t.Error("still noted")
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("the file is still there")
	}
}
