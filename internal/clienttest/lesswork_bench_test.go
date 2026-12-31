package clienttest

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

func benchClient(b *testing.B) (*client.Client, *meta.Bucket) {
	c, err := New(b.TempDir(), 3, 1<<20)
	if err != nil {
		b.Fatal(err)
	}
	cl := c.Client("s3")
	b.Cleanup(func() { cl.Close(); c.Close() })
	bk, err := cl.CreateBucket(b.Context(), &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		b.Fatal(err)
	}
	return cl, bk
}

// BenchmarkBuild is an upload until its content is read, before it is stored.
func BenchmarkBuild(b *testing.B) {
	for _, size := range []int{2 << 10, 100 << 10, 1 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			cl, bk := benchClient(b)
			data := random(size)
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				x, err := cl.Build(b.Context(), bk, bytes.NewReader(data), false)
				if err != nil {
					b.Fatal(err)
				}
				cl.Discard(x)
			}
		})
	}
}

// BenchmarkRange is 4 KiB somewhere in 512 MiB, more than memory keeps.
func BenchmarkRange(b *testing.B) {
	cl, bk := benchClient(b)
	const size = 512 << 20
	x, err := cl.Build(b.Context(), bk, io.LimitReader(rand.NewChaCha8([32]byte{}), size), false)
	if err != nil {
		b.Fatal(err)
	}
	i, err := cl.Put(b.Context(), &meta.PutObject{Bucket: "demo", Path: "f", Attrs: meta.Attrs{}}, x)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		f := cl.Reader(b.Context(), i, rand.Int64N(size-4096), 4096)
		if n, err := io.Copy(io.Discard, f); err != nil || n != 4096 {
			b.Fatal(n, err)
		}
		f.Close()
	}
}
