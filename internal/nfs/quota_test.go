package nfs

import (
	"bytes"
	"testing"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/meta"
)

// A mount refuses what doesn't fit before it says that it is written, and what it
// said is written is saved.
func TestQuota(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a := x.machine("a")
	set := func(n uint64) {
		_, err := a.c.UpdateBucket(a.ctx, &meta.UpdateBucket{Name: "files", Quota: &n})
		x.ok(err)
		a.s.quotas.mu.Lock()
		a.s.quotas.buckets = nil // as if it was a while ago
		a.s.quotas.mu.Unlock()
	}
	set(20_000)
	x.ok(a.write(x.ino, 0, bytes.Repeat([]byte("a"), 15_000)))
	x.ok(a.write(x.ino, 5_000, bytes.Repeat([]byte("b"), 10_000))) // none of it is new
	x.ok(a.write(x.ino, 15_000, bytes.Repeat([]byte("c"), 5_000)))
	_, _, err := a.s.write(a.ctx, &gonfs.WriteRequest{Cred: &gonfs.Cred{Known: true}, Ino: x.ino, Off: 20_000, Data: []byte("d"), Epoch: a.s.currentEpoch()})
	if codeOf(err) != gonfs.NFSStatusDQuot {
		t.Fatal("one byte too many:", err)
	}
	x.ok(a.sync(x.ino))
	x.ok(a.s.flushAll())
	b, err := a.c.Bucket(a.ctx, "files")
	if x.ok(err); b.Bytes != 20_000 {
		t.Error(b.Bytes, "bytes")
	}
	x.ok(a.write(x.ino, 0, []byte("in place")))
	x.ok(a.sync(x.ino))

	s, err := a.b.FSStat(a.ctx, x.ino)
	if x.ok(err); s.TotalSize != 20_000 || s.FreeSize != 0 {
		t.Errorf("%+v", s)
	}

	// With less than there is, what is there can be changed, and shrink.
	set(10_000)
	x.ok(a.write(x.ino, 100, []byte("in place")))
	x.ok(a.sync(x.ino))
	_, err = a.c.Truncate(a.ctx, x.ino, 1000, 0)
	x.ok(err)
	if _, err = a.c.Truncate(a.ctx, x.ino, 10_001, 0); meta.CodeOf(err) != meta.Quota {
		t.Error("made longer:", err)
	}
	set(0)
	_, err = a.c.Truncate(a.ctx, x.ino, 1<<30, 0)
	x.ok(err)
}
