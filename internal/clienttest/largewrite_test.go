package clienttest

import (
	"bytes"
	"crypto/rand"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A large write is several changes. The content of the next is uploaded while
// one is still being made, but they are made in their order, and none after one
// that failed.
func TestLargeWriteInParts(t *testing.T) {
	const part = 64 * cs
	data := make([]byte, 4*part+100)
	rand.Read(data)
	write := func(cl *client.Client, ino uint64) error {
		_, err := cl.WriteAt(t.Context(), ino, []client.Span{{Off: 0, Data: data}}, 1)
		return err
	}
	has := func(c *Cluster, ino uint64, n int) {
		t.Helper()
		cl := c.Client("b")
		defer cl.Close()
		i, err := cl.Inode(t.Context(), ino)
		if err != nil || int(i.Size) != n {
			t.Error("size", i, err, "want", n)
			return
		}
		got := make([]byte, n)
		if k, _, err := cl.ReadAt(t.Context(), ino, got, 0); n > 0 && (k != n || err != nil && err != io.EOF) || !bytes.Equal(got, data[:n]) {
			t.Error("other content", k, err)
		}
	}

	c, cl, b := setup(t)
	i := put(t, cl, b, "f", nil)
	var puts, patches atomic.Int64
	c.Fail = func(what string) error {
		if strings.HasPrefix(what, "put:") {
			puts.Add(1)
		}
		if what == "command:patch" {
			if n := patches.Add(1); n < 5 {
				has(c, i.Ino, int(n-1)*part) // those before it, and only those
				for end := time.Now().Add(5 * time.Second); puts.Load() <= n*64*2; time.Sleep(time.Millisecond) {
					if time.Now().After(end) {
						t.Error("nothing of the next is uploaded while", n, "is made")
						break
					}
				}
			}
		}
		return nil
	}
	if err := write(cl, i.Ino); err != nil {
		t.Fatal(err)
	}
	if n := patches.Load(); n != 5 {
		t.Error(n, "changes")
	}
	c.Fail = nil
	has(c, i.Ino, len(data))

	g := put(t, cl, b, "g", nil)
	patches.Store(0)
	c.Fail = func(what string) error {
		if what == "command:patch" && patches.Add(1) >= 2 {
			return &meta.Error{Code: meta.Invalid, Text: "not this one"}
		}
		return nil
	}
	if err := write(cl, g.Ino); meta.CodeOf(err) != meta.Invalid {
		t.Error("not told why:", err)
	}
	if n := patches.Load(); n != 2 {
		t.Error(n, "changes were tried")
	}
	c.Fail = nil
	has(c, g.Ino, part)
	if err := write(cl, g.Ino); err != nil { // as the mount does
		t.Fatal(err)
	}
	has(c, g.Ino, len(data))
}
