package clienttest

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// Who reads content that has no copy anywhere is told so, and not to wait. With one
// on a server that is only away it is worth waiting.
func TestLostContent(t *testing.T) {
	c, err := New(t.TempDir(), 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	x := c.Client("x")
	defer x.Close()
	b, err := x.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := x.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "f", Kind: meta.File})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.WriteAt(t.Context(), f.Ino, []client.Span{{Data: []byte("content")}}, 1); err != nil {
		t.Fatal(err)
	}
	read := func() meta.Code {
		y := c.Client("y") // which knows nothing yet
		defer y.Close()
		_, _, err := y.ReadAt(t.Context(), f.Ino, make([]byte, 7), 0)
		if err == io.EOF {
			err = nil
		}
		if err != nil && meta.CodeOf(err) == "" {
			t.Fatal(err)
		}
		return meta.CodeOf(err)
	}
	if c := read(); c != meta.OK {
		t.Fatal(c)
	}
	c.Fail = func(what string) error {
		if strings.HasPrefix(what, "get:") {
			return errors.New("it is away")
		}
		return nil
	}
	if c := read(); c != meta.Unavailable {
		t.Error("with copies that are only out of reach:", c)
	}
	c.Fail = nil
	var chunk *meta.Chunk
	c.State.View(func(v *meta.View) error {
		chunk, _ = v.Chunk(chunkstore.Sum([]byte("content")))
		return nil
	})
	var gone []meta.Receipt
	for _, x := range chunk.Copies {
		gone = append(gone, meta.Receipt{Hash: chunk.Hash, Copy: x})
	}
	if _, err := c.Apply(meta.NewCommand("copies-lose", &meta.LoseCopies{Copies: gone})); err != nil {
		t.Fatal(err)
	}
	if c := read(); c != meta.Lost {
		t.Error("without any copy:", c)
	}
}
