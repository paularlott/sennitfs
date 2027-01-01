package clienttest

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// While nothing happens the lease goes on without a gap, so that the kernel keeps
// what it has. It is renewed well before its end, and not as it ends.
func TestQuietKeeps(t *testing.T) {
	c, err := New(t.TempDir(), 1, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Fail = func(what string) error {
		if what == "watch" {
			time.Sleep(10 * time.Millisecond) // a network, and a master with work to do
		}
		return nil
	}
	ctx := t.Context()
	var told atomic.Int64
	a := client.New(client.Config{Cluster: c, Gateway: "a", Kind: "test", Patience: 10 * time.Second, Remember: 1 << 20,
		OnTouched: func(meta.KeyKind, uint64, string) {},
		OnStale:   func(l []client.Known) { told.Add(int64(len(l))) },
	})
	defer a.Close()
	b, err := a.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", Copies: 1})
	if err != nil {
		t.Fatal(err)
	}
	for n := range 10 {
		if _, err := a.Make(ctx, &meta.Make{Parent: b.Root, Name: fmt.Sprint("f", n), Kind: meta.File, Mode: 0644}); err != nil {
			t.Fatal(err)
		}
	}
	// A busy computer can make one renewal late, but not one in every two seconds.
	for range 5 {
		eventually(t, "the files are known", func() bool {
			l, err := a.ReadDir(ctx, b.Root, "", 1000)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range l.List {
				if _, name, attrs := a.Keeps(e.Ino); !name || !attrs {
					return false
				}
			}
			return len(l.List) == 10
		})
		told.Store(0)
		time.Sleep(2 * time.Second)
		if told.Load() == 0 {
			return
		}
		t.Log("told to forget", told.Load())
	}
	t.Error("the kernel was told to forget what it has, although nothing happened")
}
