package clienttest

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A change is made, its answer is lost, and the session ends before the client
// asks again. The client can't say whether it was made, and isn't told of its own
// changes. So what it remembers from before mustn't be used any more.
func TestLostAnswerThenSession(t *testing.T) {
	c, err := New(t.TempDir(), 3, cs)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cl := client.New(client.Config{Cluster: c, Gateway: "a", Kind: "mount", Patience: 5 * time.Second, Remember: 1 << 20})
	defer cl.Close()
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File, Mode: 0666})
	if err != nil {
		t.Fatal(err)
	}
	read := func() string {
		p := make([]byte, 10)
		n, _, err := cl.ReadAt(t.Context(), i.Ino, p, 0)
		if n == 0 {
			t.Fatal(err)
		}
		return string(bytes.Clone(p[:n]))
	}
	if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Data: []byte("before")}}, 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the file is remembered", func() bool { read(); return cl.Remembered(i.Ino) != nil })

	var once atomic.Bool
	c.Fail = func(what string) error {
		if what != "after:command:patch" || once.Swap(true) {
			return nil
		}
		var id uint64
		c.State.View(func(v *meta.View) error {
			for _, s := range v.Sessions() {
				id = s.ID
			}
			return nil
		})
		if _, err := c.Apply(meta.NewCommand("session-end", &meta.EndSession{ID: id})); err != nil {
			t.Error(err)
		}
		return errors.New("the connection broke")
	}
	_, err = cl.WriteAt(t.Context(), i.Ino, []client.Span{{Data: []byte("after!")}}, 2)
	var u *client.Unknown
	if !errors.As(err, &u) {
		t.Fatalf("it says %v, and not that it isn't known", err)
	}
	if s := read(); s != "after!" {
		t.Errorf("it still reads %q", s)
	}
}

// A save that ends with its session, as the locks are gone, isn't made under the next.
func TestEndedThenSession(t *testing.T) {
	c, cl, b := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cl.Make(ctx, &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File}); err == nil {
		t.Error("it says that it was made")
	}
	if _, err := c.Client("other").Lookup(t.Context(), b.Root, "f"); meta.CodeOf(err) != meta.NoEntry {
		t.Errorf("it was made: %v", err)
	}
}
