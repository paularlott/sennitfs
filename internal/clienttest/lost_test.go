package clienttest

import (
	"context"
	"testing"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

// A change whose context ends in OnSessionLost must not be made in the next session.
func TestNoRetryAfterSessionLost(t *testing.T) {
	c, err := New(t.TempDir(), 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.State.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cl := client.New(client.Config{Cluster: c, Gateway: "a", Kind: "nfs", OnSessionLost: cancel})
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 1})
	if err != nil {
		t.Fatal(err)
	}
	c.State.View(func(v *meta.View) error {
		id := v.Sessions()[0].ID
		go c.Command(t.Context(), meta.NewCommand("session-end", &meta.EndSession{ID: id}))
		return nil
	})
	for n := 1; n != 0; {
		c.State.View(func(v *meta.View) error { n = len(v.Sessions()); return nil })
	}
	if _, err := cl.Make(ctx, &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File}); err == nil {
		t.Fatal("made, though its context ended with the session")
	}
}
