package tree_test

import (
	"fmt"
	"testing"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/clienttest"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/tree"
)

// BenchmarkFill is what a master does to fill a clone, for each file.
func BenchmarkFill(b *testing.B) {
	c, err := clienttest.New(b.TempDir(), 3, 1<<20)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	s := c.Client("b")
	defer s.Close()
	if _, err := s.CreateBucket(b.Context(), &meta.CreateBucket{Name: "demo", Copies: 2}); err != nil {
		b.Fatal(err)
	}
	const dirs, files = 1000, 7
	bk, err := s.Bucket(b.Context(), "demo")
	if err != nil {
		b.Fatal(err)
	}
	mk := func(parent uint64, name string, kind meta.Kind) uint64 {
		i, err := s.Make(b.Context(), &meta.Make{Parent: parent, Name: name, Kind: kind, Mode: 0755})
		if err != nil {
			b.Fatal(err)
		}
		return i.Ino
	}
	up := mk(bk.Root, "src", meta.Dir)
	at := uint64(0)
	for d := range dirs {
		if d%20 == 0 {
			at = mk(up, fmt.Sprint(d), meta.Dir)
		}
		in := mk(at, fmt.Sprint(d), meta.Dir)
		for f := range files {
			if _, err := s.WriteAt(b.Context(), mk(in, fmt.Sprint(f, ".php"), meta.File), []client.Span{{Data: []byte(fmt.Sprintf("content %d %d", d, f))}}, 1); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ResetTimer()
	n := 0
	for b.Loop() {
		n++
		if _, err := tree.Copy(b.Context(), s, "demo/src", fmt.Sprint("demo/c", n), tree.Options{}); err != nil {
			b.Fatal(err)
		}
		if _, err := c.FillAll(1 << 30); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*dirs*(files+1)), "ns/file")
}
