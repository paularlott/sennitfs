package wire

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
)

var quietLog = slog.New(slog.DiscardHandler)

func serve(t *testing.T, k ClusterKey, mux *http.ServeMux) string {
	t.Helper()
	conf, _, err := k.TLS()
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := Serve(l, mux, conf, nil, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { s.Close() })
	return l.Addr().String()
}

func directory(c *Caller, l ...Peer) *Directory {
	d, _ := NewDirectory(c, l, "", quietLog)
	return d
}

func caller(t *testing.T, k ClusterKey) *Caller {
	t.Helper()
	_, conf, err := k.TLS()
	if err != nil {
		t.Fatal(err)
	}
	return NewCaller(conf)
}

func TestOnlyWithTheKey(t *testing.T) {
	k := NewClusterKey()
	mux := http.NewServeMux()
	var got atomic.Int32
	Handle(mux, "/x", func(_ context.Context, s *string) (any, error) { got.Add(1); return *s + "!", nil })
	addr := serve(t, k, mux)
	var out string
	if err := caller(t, k).Call(t.Context(), addr, "/x", "hello", &out); err != nil || out != "hello!" {
		t.Fatal(out, err)
	}
	if err := caller(t, NewClusterKey()).Call(t.Context(), addr, "/x", "hello", &out); err == nil {
		t.Fatal("served somebody with another key")
	}
	// Without a certificate at all.
	_, conf, _ := k.TLS()
	conf.GetClientCertificate = nil
	if err := NewCaller(conf).Call(t.Context(), addr, "/x", "hello", &out); err == nil {
		t.Fatal("served somebody without a certificate")
	}
	if got.Load() != 1 {
		t.Fatal("handled", got.Load())
	}
	// A server with another key isn't believed.
	if err := caller(t, NewClusterKey()).Call(t.Context(), serve(t, k, mux), "/x", "hello", &out); err == nil {
		t.Fatal("believed a server with another key")
	}
}

func TestErrorsKeepTheirCode(t *testing.T) {
	k := NewClusterKey()
	mux := http.NewServeMux()
	Handle(mux, "/x", func(context.Context, *string) (any, error) {
		return nil, &meta.Error{Code: meta.Locked, Lock: &meta.Lock{Owner: "me"}}
	})
	Handle(mux, "/y", func(context.Context, *string) (any, error) { return nil, errors.New("plain") })
	c, addr := caller(t, k), serve(t, k, mux)
	var e *meta.Error
	if err := c.Call(t.Context(), addr, "/x", "", nil); !errors.As(err, &e) || e.Code != meta.Locked || e.Lock.Owner != "me" {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), addr, "/y", "", nil); err == nil || errors.As(err, &e) {
		t.Fatal(err)
	}
}

// Who only knows one master finds the others, also when they changed, and
// doesn't listen to those of another cluster.
func TestDirectory(t *testing.T) {
	k := NewClusterKey()
	c := caller(t, k)
	var says atomic.Pointer[MasterList]
	mux := http.NewServeMux()
	Handle(mux, "/master/masters", func(context.Context, *struct{}) (any, error) { return says.Load(), nil })
	addr := serve(t, k, mux)
	file := filepath.Join(t.TempDir(), "masters.json")
	open := func() *Directory {
		d, err := NewDirectory(c, []Peer{{"m1", addr}}, file, quietLog)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	is := func(d *Directory, n int) {
		t.Helper()
		if l, _ := d.Masters(); len(l) != n {
			t.Fatalf("knows %v, not %d", l, n)
		}
	}
	three := &MasterList{Cluster: "a", Epoch: 1, Index: 7, Masters: []Peer{{"m2", "x"}, {"m3", "y"}, {"m4", "z"}}}
	d := open()
	says.Store(three)
	d.Refresh(t.Context())
	is(d, 3)
	d = open() // remembered
	is(d, 3)
	says.Store(&MasterList{Cluster: "other", Epoch: 9, Index: 9, Masters: []Peer{{"m1", addr}}})
	d.Refresh(t.Context()) // m1, as configured, was begun anew by mistake
	is(d, 3)
	d = open()
	says.Store(&MasterList{Cluster: "a", Epoch: 1, Index: 6, Masters: []Peer{{"m1", addr}}})
	d.Refresh(t.Context()) // m1 is behind
	is(d, 3)
	d = open()
	rescued := &MasterList{Cluster: "0001000000000000-x", Epoch: 1, Index: 1, Masters: []Peer{{"m1", addr}}}
	says.Store(rescued)
	d.Refresh(t.Context()) // all were lost, and m1 made anew from a copy
	is(d, 1)
	d = open()
	says.Store(three)
	d.Refresh(t.Context()) // from before that
	is(d, 1)
}

// A master that was begun anew by mistake doesn't get to tell those of the
// cluster it was in anything.
func TestOfCluster(t *testing.T) {
	k := NewClusterKey()
	mux, in := http.NewServeMux(), http.NewServeMux()
	Handle(in, "/master/x", func(context.Context, *struct{}) (any, error) { return nil, nil })
	mux.Handle("/master/", OfCluster(func() string { return "a" }, in))
	addr, c := serve(t, k, mux), caller(t, k)
	for id, ok := range map[string]bool{"": true, "a": true, "b": false} {
		if err := c.With(headerCluster, id).Call(t.Context(), addr, "/master/x", struct{}{}, nil); (err == nil) != ok {
			t.Errorf("cluster %q: %v", id, err)
		}
	}
}

// Many requests at once find the active master soon, wherever it is and
// whatever the others say.
func TestFindsTheActiveMaster(t *testing.T) {
	k := NewClusterKey()
	var active atomic.Int32
	names := []string{"a", "b", "c"}
	var peers []Peer
	for i, n := range names {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /master/query", func(w http.ResponseWriter, r *http.Request) {
			if at := active.Load(); int(at) != i {
				hint := names[at]
				if i == 0 {
					hint = ""
				}
				Fail(w, &meta.Error{Code: meta.NotActive, Text: hint})
				return
			}
			Answer(w, meta.Encode(&meta.Answer{Body: meta.Encode(&meta.Info{ChunkSize: 1})}))
		})
		peers = append(peers, Peer{n, serve(t, k, mux)})
	}
	cl := client.New(client.Config{Cluster: NewRemote(caller(t, k), directory(caller(t, k), peers...)), Gateway: "x", Patience: 10 * time.Second})
	for round := range 9 {
		active.Store(int32(round * 2 % 3))
		var wg sync.WaitGroup
		took := make([]time.Duration, 2+round*4)
		for i := range took {
			wg.Go(func() {
				begun := time.Now()
				var out meta.Info
				if err := cl.Query(t.Context(), "info", &meta.QInfo{}, &out); err != nil {
					t.Error(err)
				}
				took[i] = time.Since(begun)
			})
		}
		wg.Wait()
		if m := slices.Max(took); m > 700*time.Millisecond {
			t.Errorf("round %d: %v to find it", round, m)
		}
	}
}

// Both sides refuse another version, and say so, over either protocol.
func TestOtherVersion(t *testing.T) {
	k := NewClusterKey()
	for ver, ok := range map[string]bool{version.Version: true, version.Version + "77": true, "0.0.1": false, "99.0.0": false, "": false} {
		sc, _, err := k.tls(ver)
		if err != nil {
			t.Fatal(err)
		}
		_, cc, _ := k.TLS()
		_, other, _ := k.tls(ver)
		mine, _, _ := k.TLS()
		for name, c := range map[string][2]*tls.Config{"server": {sc, cc}, "client": {mine, other}} {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /x", func(w http.ResponseWriter, r *http.Request) { Answer(w, []byte("y")) })
			s := Serve(l, mux, c[0], nil, slog.New(slog.DiscardHandler))
			call := NewCaller(c[1])
			_, err = call.Bytes(t.Context(), http.MethodGet, l.Addr().String(), "/x", nil)
			r, err2 := call.Do(t.Context(), http.MethodGet, l.Addr().String(), "/x", nil)
			if err2 == nil {
				r.Body.Close()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			reach := NewRemote(call, directory(call, Peer{ID: "m", Addr: l.Addr().String()})).Reach(ctx, func(error) {})
			cancel()
			if ok != (reach == nil) || !ok && name == "server" && !errors.Is(reach, version.ErrOther) {
				t.Errorf("another %s with version %q can be reached: %v", name, ver, reach)
			}
			if (err == nil) != ok || (err2 == nil) != ok {
				t.Errorf("another %s with version %q: %v, %v", name, ver, err, err2)
			}
			if !ok && name == "server" && !strings.Contains(err.Error(), "this is \""+version.Version) {
				t.Errorf("the reason isn't given: %v", err)
			}
			call.Close()
			s.Close()
		}
	}
}
