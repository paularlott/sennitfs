package meta

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/paularlott/sennit/internal/mlog"
)

// BenchmarkSmallWrite is what a master does for a synced write of 4 KiB in a
// state with many files, with pauses as between writes that somebody waits for:
// a processor that rests in them is several times as slow. Run it on machines
// like those the masters are to run on:
//
//	go test ./internal/meta -run '^$' -bench SmallWrite -benchtime 5000x
//
// BENCH_FILES (300000) is how many files there are, and BENCH_DIR a folder on
// the disk to be used.
func BenchmarkSmallWrite(b *testing.B) {
	CheckRecent = false
	defer func() { CheckRecent = true }()
	files := 300_000
	fmt.Sscan(os.Getenv("BENCH_FILES"), &files)
	dir, err := os.MkdirTemp(os.Getenv("BENCH_DIR"), "bench")
	if err != nil {
		b.Fatal(err)
	}
	defer os.RemoveAll(dir)
	s, err := Open(dir, 0, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { s.Close() }()
	var index, session, seq uint64
	entry := func(op string, body any, carry ...[]byte) mlog.Entry {
		index++
		c := NewCommand(op, body)
		c.Now = time.Now().UnixNano()
		if session != 0 {
			seq++
			c.Session, c.Seq, c.Done = session, seq, seq-min(seq, 4)
		}
		if carry != nil {
			c.Carry, c.CarryOn = carry, 2
		}
		return mlog.Entry{Index: index, Epoch: 1, Data: Encode(c)}
	}
	apply := func(es ...mlog.Entry) *Reply {
		l, err := s.Apply(es)
		if err != nil {
			b.Fatal(err)
		}
		for _, r := range l {
			if e := r.(*Reply).Err; e != nil {
				b.Fatal(e)
			}
		}
		return l[len(l)-1].(*Reply)
	}
	hour := int64(time.Hour)
	apply(entry("init", &Init{ChunkSize: 1 << 20, Timing: Timing{Ticket: hour, Unused: 24 * hour, Session: 24 * hour, Removed: hour, Build: hour}}))
	disk := func(n int) string { return fmt.Sprintf("6d1b2c1e-5d5c-4c54-9a53-%012d", n) }
	for n := range 3 {
		id := fmt.Sprint("node", n)
		apply(entry("server-put", &PutServer{Server: Server{ID: id, Machine: id, Addr: id, Disks: []Disk{{ID: disk(n)}}}}))
	}
	stored := func(n uint64) (Hash, []Receipt) {
		h := Hash(sha256.Sum256(binary.BigEndian.AppendUint64(nil, n)))
		var l []Receipt
		for i := range 2 {
			at := int(n+uint64(i)) % 3
			c := Copy{Server: fmt.Sprint("node", at), Disk: disk(at)}
			rand.Read(c.Stamp[:])
			l = append(l, Receipt{Hash: h, Copy: c})
		}
		return h, l
	}
	apply(entry("bucket-create", &CreateBucket{Name: "files", Copies: 2, FileMode: 0644, DirMode: 0755}))
	var ses Session
	Decode(apply(entry("session-open", &OpenSession{Gateway: "g", Kind: "mount"})).Body, &ses)
	session = ses.ID
	for n := 0; n < files; {
		var es []mlog.Entry
		for range 128 {
			h, l := stored(uint64(n))
			es = append(es, entry("put-object", &PutObject{Bucket: "files", Path: fmt.Sprintf("data/%04d/document-%d.php", n/7, n), Pieces: []Piece{{Hash: h, Size: 20000}}, Size: 20000, Receipts: l, Ticket: time.Now().UnixNano()}))
			n++
		}
		apply(es...)
	}
	if s.Close(); err != nil {
		b.Fatal(err)
	}
	if s, err = Open(dir, 0, nil); err != nil {
		b.Fatal(err)
	}
	var root uint64
	s.View(func(v *View) error { x, err := v.Bucket("files"); root = x.Root; return err })

	for _, pause := range []time.Duration{0, time.Millisecond} {
		b.Run(fmt.Sprint("pause=", pause), func(b *testing.B) {
			var f Inode
			Decode(apply(entry("make", &Make{Parent: root, Name: fmt.Sprint("db", index), Kind: File, Mode: 0644})).Body, &f)
			const pieces, layers = 64, 24
			has, is := [pieces]int{}, [pieces]Hash{}
			fold := func(p int) {
				h, l := stored(1<<40 + index)
				r := &Patch{Ino: f.Ino, Swaps: []Swap{{Idx: uint64(p), New: h, Size: 1 << 20}}, Receipts: l, Ticket: time.Now().UnixNano()}
				s.View(func(v *View) error {
					x, _ := v.t.piece(f.Ino, uint64(p))
					r.Swaps[0].Old = x.ID()
					return nil
				})
				apply(entry("patch", r))
				has[p], is[p] = 0, h
			}
			for p := range pieces {
				fold(p)
			}
			data := make([]byte, 4096)
			var all, last time.Duration
			b.ResetTimer()
			for n := range b.N {
				p := n * 7919 % pieces
				if has[p] == layers {
					b.StopTimer()
					fold(p)
					b.StartTimer()
				}
				rand.Read(data)
				h := Hash(sha256.Sum256(data))
				e := entry("patch", &Patch{Ino: f.Ino, Adds: []Add{{Idx: uint64(p), Layer: Layer{Off: uint32(has[p]) * 4096, Len: 4096, Size: 4096, Hash: h}}}}, data)
				has[p]++
				time.Sleep(pause)
				begun := time.Now()
				if err := s.WorkAhead([]mlog.Entry{e}); err != nil {
					b.Fatal(err)
				}
				worked := time.Now()
				apply(e)
				all += time.Since(begun)
				last += time.Since(worked)
			}
			b.ReportMetric(0, "ns/op")
			b.ReportMetric(float64(all.Nanoseconds())/float64(b.N)/1000, "us/write")
			b.ReportMetric(float64(last.Nanoseconds())/float64(b.N)/1000, "us/write-once-it-counts")
		})
	}
}
