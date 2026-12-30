package wire

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Many requests of all sizes at once, some given up, each get their own answer.
func TestMuxManyAtOnce(t *testing.T) {
	k := NewClusterKey()
	mux := http.NewServeMux()
	ended := make(chan struct{}, 10000)
	mux.HandleFunc("PUT /echo/{n}", func(w http.ResponseWriter, r *http.Request) {
		b, err := ReadBody(w, r, 8<<20)
		if err != nil {
			Fail(w, err)
			return
		}
		w.Write([]byte(r.PathValue("n") + " "))
		w.Write(b)
	})
	mux.HandleFunc("POST /wait", func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done(); ended <- struct{}{} })
	mux.HandleFunc("POST /panic", func(w http.ResponseWriter, r *http.Request) { panic("oh") })
	c, addr := caller(t, k), serve(t, k, mux)
	defer c.Close()
	var wg sync.WaitGroup
	for g := range 32 {
		wg.Go(func() {
			for n := range 60 {
				body := make([]byte, []int{0, 1, 300, 40 << 10, 2 << 20}[mrand.IntN(5)*mrand.IntN(5)/4])
				rand.Read(body)
				id := string(rune('a'+g%26)) + string(rune('a'+n%26))
				b, err := c.Bytes(t.Context(), http.MethodPut, addr, "/echo/"+id, body)
				if err != nil || !bytes.Equal(b, append([]byte(id+" "), body...)) {
					t.Errorf("wrong answer of %d bytes for %d: %v", len(b), len(body), err)
				}
				if n%20 == 0 {
					ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
					if _, err := c.Bytes(ctx, http.MethodPost, addr, "/wait", nil); !errors.Is(err, context.DeadlineExceeded) {
						t.Error(err)
					}
					cancel()
					if _, err := c.Bytes(t.Context(), http.MethodPost, addr, "/panic", nil); err == nil || !strings.Contains(err.Error(), "oh") {
						t.Error(err)
					}
				}
			}
		})
	}
	wg.Wait()
	for range 32 * 3 { // the server was told of each that was given up
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatal("a request given up goes on")
		}
	}
	if _, err := c.Bytes(t.Context(), http.MethodPost, addr, "/none", nil); err == nil || !strings.Contains(err.Error(), "Not Found") {
		t.Fatal(err)
	}
}

// A server that takes connections and then nothing more is given up on soon,
// however long the request may take, and the next one gets a new connection. A
// slow answer from a living one is waited for.
func TestMuxSilence(t *testing.T) {
	t.Parallel()
	k := NewClusterKey()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /slow", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(silent + 2*time.Second)
		w.Write([]byte("done"))
	})
	real := serve(t, k, mux)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var mu sync.Mutex
	stuck := true
	go func() { // passes bytes on, until it is stuck
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, _ := net.Dial("tcp", real)
			pass := func(a, b net.Conn) {
				buf := make([]byte, 1<<16)
				for {
					n, err := a.Read(buf)
					if err != nil {
						b.Close()
						return
					}
					mu.Lock()
					s := stuck
					mu.Unlock()
					if s && n > 0 && time.Since(begun) > 0 && buf[0] == 23 && len(buf[:n]) < 200 {
						continue // application data, after the handshake
					}
					b.Write(buf[:n])
				}
			}
			go pass(in, out)
			go pass(out, in)
		}
	}()
	c := caller(t, k)
	defer c.Close()
	begun := time.Now()
	if _, err := c.Bytes(t.Context(), http.MethodPost, l.Addr().String(), "/slow", nil); err == nil || time.Since(begun) > 2*silent {
		t.Fatal(err, time.Since(begun))
	}
	mu.Lock()
	stuck = false
	mu.Unlock()
	if b, err := c.Bytes(t.Context(), http.MethodPost, l.Addr().String(), "/slow", nil); err != nil || string(b) != "done" {
		t.Fatal(string(b), err)
	}
}

func TestMuxServerGoes(t *testing.T) {
	k := NewClusterKey()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /x", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") })
	mux.HandleFunc("POST /wait", func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	conf, _, _ := k.TLS()
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	s := Serve(l, mux, conf, nil, quietLog)
	c := caller(t, k)
	if _, err := c.Bytes(t.Context(), http.MethodPost, l.Addr().String(), "/x", nil); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, func() { s.Close() })
	begun := time.Now()
	if _, err := c.Bytes(t.Context(), http.MethodPost, l.Addr().String(), "/wait", nil); err == nil || time.Since(begun) > time.Second {
		t.Fatal(err, time.Since(begun))
	}
	l2, err := net.Listen("tcp", l.Addr().String())
	if err != nil {
		t.Skip(err)
	}
	s2 := Serve(l2, mux, conf, nil, quietLog)
	defer s2.Close()
	if _, err := c.Bytes(t.Context(), http.MethodPost, l.Addr().String(), "/x", nil); err != nil {
		t.Fatal("after a restart:", err)
	}
}

func BenchmarkCall(b *testing.B) {
	k := NewClusterKey()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /x", func(w http.ResponseWriter, r *http.Request) { b, _ := ReadBody(w, r, 1<<20); Answer(w, b) })
	sc, cc, _ := k.TLS()
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	s := Serve(l, mux, sc, nil, quietLog)
	defer s.Close()
	c, body := NewCaller(cc), make([]byte, 200)
	b.Run("frames", func(b *testing.B) {
		for b.Loop() {
			c.Bytes(b.Context(), http.MethodPost, l.Addr().String(), "/x", body)
		}
	})
	b.Run("http", func(b *testing.B) {
		for b.Loop() {
			r, err := c.Do(b.Context(), http.MethodPost, l.Addr().String(), "/x", body)
			if err != nil {
				b.Fatal(err)
			}
			io.ReadAll(r.Body)
			r.Body.Close()
		}
	})
}

// Connections that nobody uses are closed, and made again when needed. One that
// waits for an answer isn't unused.
func TestMuxIdle(t *testing.T) {
	t.Parallel()
	k := NewClusterKey()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /slow", func(w http.ResponseWriter, r *http.Request) { time.Sleep(3 * time.Second); w.Write([]byte("done")) })
	mux.HandleFunc("PUT /x", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("x")) })
	c, addr := caller(t, k).Idle(time.Second), serve(t, k, mux)
	defer c.Close()
	open := func() (n int) {
		ls := c.pool.to(addr)
		ls.mu.Lock()
		defer ls.mu.Unlock()
		for _, l := range ls.list {
			if l != nil {
				n++
			}
		}
		return n
	}
	for range 3 {
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if _, err := c.Bytes(t.Context(), http.MethodPut, addr, "/x", make([]byte, 100<<10)); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if open() == 0 {
			t.Error("closed while in use")
		}
		time.Sleep(2 * time.Second)
		if n := open(); n != 0 {
			t.Error(n, "connections are open, unused")
		}
	}
	if b, err := c.Bytes(t.Context(), http.MethodPost, addr, "/slow", nil); err != nil || string(b) != "done" {
		t.Error("a slow answer:", string(b), err)
	}
	// Requests just when they are being closed all get their answer.
	for n := range 40 {
		time.Sleep(time.Duration(950+n*15) * time.Millisecond / 10 * time.Duration(1+n%2*9))
		if _, err := c.Bytes(t.Context(), http.MethodPut, addr, "/x", nil); err != nil {
			t.Error(n, err)
		}
	}
}

// What a handler writes belongs to it again once Write returned.
func TestAnswerKeepsNothing(t *testing.T) {
	b := []byte("an error")
	a := &answer{h: http.Header{}}
	a.Write(b)
	copy(b, "another!")
	if string(a.whole) != "an error" {
		t.Errorf("%q", a.whole)
	}
}
