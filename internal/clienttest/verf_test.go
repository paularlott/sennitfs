package clienttest

import (
	"testing"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

// A file made with a verifier can be asked for again by the one who made it,
// and by nobody else.
func TestMakeAgain(t *testing.T) {
	c, err := New(t.TempDir(), 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.State.Close()
	cl := client.New(client.Config{Cluster: c, Gateway: "a", Kind: "nfs"})
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 1})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(verf string) (*meta.Inode, error) {
		return cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File, Verf: verf})
	}
	first, err := ask("one")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := ask("one"); err != nil || again.Ino != first.Ino {
		t.Fatal(again, err)
	}
	for _, v := range []string{"two", ""} {
		if _, err := ask(v); meta.CodeOf(err) != meta.Exists {
			t.Errorf("%q: %v", v, err)
		}
	}
}
