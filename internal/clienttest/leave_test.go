package clienttest

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// leaving counts the leases that were given back, which takes a moment.
type leaving struct {
	*Cluster
	given, left atomic.Int32
}

func (l *leaving) Watch(ctx context.Context, w *meta.Watch) (*meta.Watched, error) {
	if !w.Leave {
		r, err := l.Cluster.Watch(ctx, w)
		if err == nil && r.Granted {
			l.given.Add(1)
		}
		return r, err
	}
	time.Sleep(50 * time.Millisecond)
	defer l.left.Add(1)
	return l.Cluster.Watch(ctx, w)
}

// A program that ends right after Close has given its lease back: nobody waits
// for it to run out.
func TestCloseGivesLeaseBack(t *testing.T) {
	c, err := New(t.TempDir(), 1, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	l := &leaving{Cluster: c}
	x := client.New(client.Config{Cluster: l, Gateway: "x", Kind: "test", Patience: 10 * time.Second, Remember: 1 << 20})
	b, err := x.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "a lease", func() bool {
		_, err := x.Inode(t.Context(), b.Root)
		return err == nil && l.given.Load() > 0
	})
	x.Close()
	if l.left.Load() != 1 {
		t.Error("the lease wasn't given back")
	}
	// One that never had any doesn't wait.
	client.New(client.Config{Cluster: l, Gateway: "y", Kind: "test", Remember: 1 << 20}).Close()
}
