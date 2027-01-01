package wire

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Requests go over the storage network while it works, whatever kind they are,
// and over the public one otherwise. Callers without routes never use it.
func TestRoutes(t *testing.T) {
	sc, cc, err := NewClusterKey().TLS()
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.DiscardHandler)
	serve := func(addr string, n *atomic.Int32) (string, func()) {
		t.Helper()
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		s := Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); Answer(w, []byte("yes")) }), sc, nil, quiet)
		return l.Addr().String(), func() { s.Close() }
	}
	var onPublic, onStorage atomic.Int32
	public, stop := serve("127.0.0.1:0", &onPublic)
	defer stop()
	storage, stopStorage := serve("127.0.0.1:0", &onStorage)

	routes := NewRoutes(quiet)
	over, plain := NewCaller(cc).Over(routes), NewCaller(cc)
	defer over.Close()
	defer plain.Close()
	ask := func(c *Caller, p, s int32) (reused bool) { // the connection of Do
		t.Helper()
		onPublic.Store(0)
		onStorage.Store(0)
		if b, err := c.Bytes(t.Context(), http.MethodGet, public, "/", nil); err != nil || string(b) != "yes" {
			t.Fatal(string(b), err)
		}
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }})
		r, err := c.Do(ctx, http.MethodGet, public, "/", nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r.Body) // or the connection may not be kept
		r.Body.Close()
		if err != nil || string(b) != "yes" {
			t.Fatal(string(b), err)
		}
		if onPublic.Load() != p || onStorage.Load() != s {
			t.Errorf("%d requests on the public network and %d on the storage network, not %d and %d", onPublic.Load(), onStorage.Load(), p, s)
		}
		return reused
	}
	ask(over, 2, 0) // nothing is known yet
	routes.Set(public, storage)
	ask(over, 0, 2) // the connection there was isn't used any more
	routes.Set(public, storage)
	routes.Replace(map[string]string{public: storage})
	if !ask(over, 0, 2) {
		t.Error("a new connection, although nothing changed")
	}
	ask(plain, 2, 0)
	routes.Replace(nil)
	ask(over, 2, 0)
	routes.Replace(map[string]string{public: storage})
	ask(over, 0, 2)

	stopStorage()
	until := time.Now().Add(5 * time.Second)
	for { // what was under way is lost, and what comes next isn't
		if _, err := over.Bytes(t.Context(), http.MethodGet, public, "/", nil); err == nil {
			break
		} else if time.Now().After(until) {
			t.Fatal(err)
		}
	}
	began := time.Now()
	ask(over, 2, 0)
	if d := time.Since(began); d > time.Second/2 {
		t.Errorf("it took %v, as if the storage network was tried each time", d)
	}
	_, stopStorage = serve(storage, &onStorage)
	defer stopStorage()
	for until := time.Now().Add(3 * storageAgain); routes.via(public) != storage; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("it isn't used again")
		}
	}
	ask(over, 0, 2)
}

// A server that doesn't run says nothing about the storage network.
func TestRoutesServerDown(t *testing.T) {
	r := NewRoutes(slog.New(slog.DiscardHandler))
	r.Set("public", "storage")
	_, _, err := r.connect(t.Context(), "public", func(context.Context, string) (net.Conn, error) { return nil, syscall.ECONNREFUSED })
	if err == nil || r.via("public") != "storage" {
		t.Error(err, r.via("public"))
	}
}
