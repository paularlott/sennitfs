package master_test

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// BenchmarkSmallFiles is what making a small file takes of the masters, for a
// gateway with a key of its own: three of them in this process, over TLS. The
// content was stored before, as disks would hide all the rest.
//
//	go test ./internal/master -run '^$' -bench SmallFiles -benchtime 100000x -count 5
func BenchmarkSmallFiles(b *testing.B) {
	l := newLab(b, 3, 2)
	ctx := b.Context()
	root := l.client("root")
	l.wait("the chunk servers", func() bool { s, err := root.Status(ctx); return err == nil && len(s.Servers) == 2 })
	if _, err := root.CreateBucket(ctx, &meta.CreateBucket{Name: "files", Copies: 2}); err != nil {
		b.Fatal(err)
	}
	key := l.newKey("bench", wire.RoleMount, false)
	c, remote := l.clientAs("bench", key), l.remoteAs(key)
	s, err := root.Status(ctx)
	if err != nil {
		b.Fatal(err)
	}
	r := meta.PutObject{Bucket: "files", Size: 2000}
	h := meta.Hash(chunkstore.Sum(make([]byte, r.Size)))
	r.Pieces = []meta.Piece{{Hash: h, Size: uint32(r.Size)}}
	for _, x := range s.Servers {
		rc, err := remote.PutChunk(ctx, meta.Address{ID: x.ID, Addr: x.Addr}, h, make([]byte, r.Size), nil)
		if err != nil {
			b.Fatal(err)
		}
		r.Receipts = append(r.Receipts, rc)
		r.Ticket = rc.At
	}
	var n atomic.Int64
	b.SetParallelism(4)
	b.ResetTimer()
	b.RunParallel(func(p *testing.PB) {
		for p.Next() {
			i, r := n.Add(1), r
			r.Path = fmt.Sprintf("d%d/f%d", i%100, i)
			if err := c.Do(ctx, "put-object", &r, nil); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
