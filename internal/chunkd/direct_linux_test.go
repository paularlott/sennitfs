package chunkd

import (
	"bytes"
	"crypto/rand"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/wire"
)

// A client gets the file a chunk is in, and tells what it read of it.
func TestDirect(t *testing.T) {
	k := wire.NewClusterKey()
	sc, cc, err := k.TLS()
	if err != nil {
		t.Fatal(err)
	}
	caller := wire.NewCaller(cc)
	defer caller.Close()
	remote := wire.NewRemote(caller, nil)
	s, err := New(config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mux := http.NewServeMux()
	s.Register(mux)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := wire.Serve(l, mux, sc, nil, slog.New(slog.DiscardHandler))
	defer srv.Close()
	data := make([]byte, 100_000)
	rand.Read(data[:50_000]) // so half of it can be compressed
	h := meta.Hash(chunkstore.Sum(data))
	at := meta.Address{ID: "x", Addr: l.Addr().String()}
	if _, err := remote.Direct(t.Context(), at, h); err == nil {
		t.Fatal("a chunk that isn't there was found")
	}
	if _, err := s.put(h, data, false, ""); err != nil {
		t.Fatal(err)
	}
	d, err := remote.Direct(t.Context(), at, h)
	if err != nil {
		t.Fatal(err)
	}
	f, err := remote.OpenPack(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if p := d.Part(h, f, 60_000, 5000); p == nil || !bytes.Equal(p.Data, data[p.Off:p.Off+len(p.Data)]) || len(p.Data) != 8192 {
		t.Fatalf("it was read as %+v", p)
	}
	s.idle.welcome(time.Hour, []string{d.Disk})
	was := s.reads.Load()
	if err := remote.Used(t.Context(), at, &chunkstore.Used{Reads: 3, Bytes: 24576, Chunks: []chunkstore.UsedChunk{{Hash: h, Disk: d.Disk}}}); err != nil {
		t.Fatal(err)
	}
	if n := s.reads.Load() - was; n != 3 {
		t.Errorf("%d reads were counted", n)
	}
	if l := s.idle.telling(); len(l) != 1 || l[0] != h {
		t.Errorf("read were %v", l)
	}
}
