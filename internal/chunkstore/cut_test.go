package chunkstore

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// cutCopy is a store as it would be after a power cut, with the pack that was
// written to ending at a place. The index is there as it was last written out.
func cutCopy(t *testing.T, s *store, at place) string {
	t.Helper()
	dir := t.TempDir()
	check(t, os.CopyFS(dir, os.DirFS(s.dir)))
	check(t, os.Truncate(filepath.Join(dir, packsName, filepath.Base(s.packs[at.pack].f.Name())), at.at))
	return dir
}

// listed returns how many chunks a store says it has. All of them have to be there.
func listed(t *testing.T, s Store) int {
	t.Helper()
	l, err := s.List(Hash{}, 1000)
	check(t, err)
	bad := 0
	for _, x := range l {
		if _, err := s.Get(x.Hash); err != nil {
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("%d of the %d chunks it says it has can't be read", bad, len(l))
	}
	return len(l)
}

func add(t *testing.T, s Store, n int) (l []Hash) {
	t.Helper()
	for range n {
		b, h := random(1000)
		put(t, s, b)
		l = append(l, h)
	}
	return l
}

// The index is never on the disk before the packs: a power cut would leave it
// saying that chunks are there which aren't. One that was being moved to
// another pack is still in the old one.
func TestIndexNotAheadOfPacks(t *testing.T) {
	o := options()
	o.FlushEvery = time.Hour
	s := open(t, t.TempDir(), o)
	old := add(t, s, 20)
	check(t, s.do(&op{kind: opRoll}))
	add(t, s, 20)
	for _, h := range old {
		b, packed, at, err := s.raw(h)
		check(t, err)
		check(t, s.do(&op{kind: opMove, hash: h, data: b, packed: packed, from: at}))
	}
	check(t, s.db.Flush())
	s.mu.RLock()
	safe := s.safe
	s.mu.RUnlock()
	k := open(t, cutCopy(t, s, safe), o)
	for _, h := range old {
		wantGet(t, k, h, nil)
	}
	listed(t, k)
}

// Should a disk have lost what it said it had, whatever way, that is found at the
// start, also when the pack ends as if nothing was missing.
func TestPackShorterThanIndex(t *testing.T) {
	o := options()
	o.FlushEvery = time.Hour
	s := open(t, t.TempDir(), o)
	add(t, s, 10)
	ten := place{s.cur.id, s.cur.size}
	add(t, s, 10)
	twenty := place{s.cur.id, s.cur.size}
	check(t, s.Sync())
	add(t, s, 20)
	check(t, s.db.Flush())
	for _, c := range []struct {
		at   place
		want int
	}{{ten, 10}, {twenty, 20}, {place{ten.pack, ten.at + 100}, 10}, {place{twenty.pack, twenty.at + 100}, 20}} {
		dir := cutCopy(t, s, c.at)
		k := open(t, dir, o)
		if n := listed(t, k); n != c.want {
			t.Errorf("cut at %d: %d chunks, not %d", c.at.at, n, c.want)
		}
		wantUsage(t, k, int64(c.want), uint64(c.want*1000))
		add(t, k, 5) // where others were
		check(t, k.Close())
		if n := listed(t, open(t, dir, o)); n != c.want+5 {
			t.Errorf("cut at %d, and 5 more: %d chunks", c.at.at, n)
		}
	}
}
