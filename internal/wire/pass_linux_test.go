package wire

import (
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestPass(t *testing.T) {
	at := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(at, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	asked := ""
	p := NewPasser(func(name string) (*os.File, error) { asked = name; return os.Open(at) }, slog.New(slog.DiscardHandler))
	defer p.Close()
	for _, who := range []*Identity{{Cluster: true}, {Name: "one with its own key"}} {
		f, err := takeFile(t.Context(), p.Socket, p.Ticket(who, "disk/7"))
		if err != nil {
			t.Fatal(who, err)
		}
		b, err := io.ReadAll(f)
		if err != nil || string(b) != "content" || asked != "disk/7" {
			t.Fatalf("%q, %q, %v", b, asked, err)
		}
		if _, err := f.Write([]byte("x")); err == nil {
			t.Fatal("it can be written to")
		}
		f.Close()
	}
	good := p.Ticket(nil, "disk/7")
	for n := range good {
		bad := append([]byte(nil), good...)
		bad[n] ^= 1
		if _, _, ok := p.check(bad); ok {
			t.Fatalf("byte %d of a ticket doesn't matter", n)
		}
	}
	asked = ""
	for _, bad := range [][]byte{good[:5], append([]byte(nil), good[:len(good)-1]...), newPasser().Ticket(nil, "disk/7")} {
		if f, err := takeFile(t.Context(), p.Socket, bad); err == nil {
			f.Close()
			t.Fatal("a bad ticket is good for a file")
		}
	}
	if asked != "" {
		t.Fatal("a file was opened for a bad ticket")
	}
	p.Close()
	if _, err := takeFile(t.Context(), p.Socket, good); err == nil {
		t.Fatal("closed, and it still gives files")
	}
}

// Another user, and one with other file systems, don't get any.
func TestMayOpen(t *testing.T) {
	a, b := pair(t)
	defer a.Close()
	defer b.Close()
	if err := mayOpen(a, false); err != nil {
		t.Fatal(err)
	}
}

func pair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	l, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: "@sennit-test-" + t.Name(), Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	b, err := net.DialUnix("unixpacket", nil, l.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	a, err := l.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}
