package meta

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// What is kept in memory follows the state: when servers change, in the same
// batch too, and when the whole state is replaced. CheckRecent, which is on in
// tests, compares all that is found there with the state.
func TestRecent(t *testing.T) {
	open := func() *State {
		s, err := Open(t.TempDir(), 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	now := time.Now().UnixNano()
	entry := func(index uint64, op string, body any) mlog.Entry {
		c := NewCommand(op, body)
		c.Now = now + int64(index)
		return mlog.Entry{Index: index, Epoch: 1, Data: Encode(c)}
	}
	disk := func(n int) string { return fmt.Sprintf("6d1b2c1e-5d5c-4c54-9a53-%012d", n) }
	server := func(index uint64, n int) mlog.Entry {
		id := fmt.Sprint("node", n)
		return entry(index, "server-put", &PutServer{Server: Server{ID: id, Machine: id, Addr: fmt.Sprint(id, "-", index), Disks: []Disk{{ID: disk(n)}}}})
	}
	// Each of these needs to know the servers and the bucket.
	write := func(index uint64, on ...int) mlog.Entry {
		data := []byte(fmt.Sprint("content ", index))
		h := Hash(sha256.Sum256(data))
		var l []Receipt
		for k, n := range on {
			l = append(l, Receipt{Hash: h, Copy: Copy{Server: fmt.Sprint("node", n), Disk: disk(n + 10*k), Stamp: Stamp{byte(n), byte(k)}}})
		}
		return entry(index, "put-object", &PutObject{Receipts: l, Ticket: now, Bucket: "files", Path: fmt.Sprint("f", index), Pieces: []Piece{{Hash: h, Size: uint32(len(data))}}, Size: uint64(len(data))})
	}
	apply := func(s *State, es ...mlog.Entry) {
		t.Helper()
		l, err := s.Apply(es)
		if err != nil {
			t.Fatal(err)
		}
		for i, r := range l {
			if e := r.(*Reply).Err; e != nil {
				t.Fatalf("entry %d: %v", es[i].Index, e)
			}
		}
	}
	// With both copies on one machine it is refused, once all servers were looked through.
	refused := func(s *State, e mlog.Entry) {
		t.Helper()
		l, err := s.Apply([]mlog.Entry{e})
		if err != nil {
			t.Fatal(err)
		}
		if e := l[0].(*Reply).Err; e == nil || e.Code != NeedChunks {
			t.Fatal(e)
		}
	}
	hour := int64(time.Hour)
	setup := &Init{ChunkSize: 1 << 20, Timing: Timing{Ticket: hour, Unused: hour, Session: hour, Removed: hour, Build: hour}}
	a := open()
	apply(a, entry(1, "init", setup), server(2, 0), entry(3, "bucket-create", &CreateBucket{Name: "files", Copies: 2}))
	apply(a, server(4, 1))
	apply(a, write(5, 0, 1))
	apply(a, write(6, 0, 1), server(7, 2), write(8, 1, 2)) // in the same batch
	refused(a, write(9, 1, 1))
	apply(a, server(10, 1), write(11, 1, 2))
	refused(a, write(12, 1, 1)) // in a later one
	if len(a.recent.servers) != 3 {
		t.Fatalf("the servers aren't kept, so this tests nothing: %d", len(a.recent.servers))
	}

	// Another master is much further, and this one gets all it has.
	b := open()
	apply(b, entry(1, "init", setup), server(2, 5), entry(3, "bucket-create", &CreateBucket{Name: "files", Copies: 1}))
	for n := uint64(4); n < 30; n++ {
		apply(b, write(n, 5))
	}
	var copied bytes.Buffer
	if err := b.Snapshot(&copied); err != nil {
		t.Fatal(err)
	}
	if err := a.Restore(&copied); err != nil {
		t.Fatal(err)
	}
	apply(a, write(30, 5))
	apply(b, write(30, 5))
	_, x, err := a.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if _, y, err := b.Digest(); err != nil || x != y {
		t.Fatal("they differ after a copy", err)
	}
}
