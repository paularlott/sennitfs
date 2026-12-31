package chunkd

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// slow is a disk that takes its time for each chunk, one after another.
type slow struct {
	chunkstore.Store
	mu sync.Mutex
}

func (s *slow) Put(h meta.Hash, b []byte) (meta.Stamp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	return s.Store.Put(h, b)
}

// Chunks for different disks are written at the same time.
func TestDisksWriteAtOnce(t *testing.T) {
	took := func(disks int) time.Duration {
		c := config(t)
		c.Disks = c.Disks[:disks]
		s, err := New(c)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for _, d := range s.disks {
			d.st = &slow{Store: d.st}
		}
		began := time.Now()
		var wg sync.WaitGroup
		for i := range 90 {
			wg.Go(func() {
				b := fmt.Appendf(nil, "chunk %d", i)
				if _, err := s.put(meta.Hash(chunkstore.Sum(b)), b, false, ""); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return time.Since(began)
	}
	one, three := took(1), took(3)
	t.Log("1 disk:", one, "3 disks:", three)
	if three > one*7/10 {
		t.Errorf("3 disks took %v, 1 disk %v", three, one)
	}
}

// Chunks are fetched over the second network if both servers are on it, and
// over the first when that doesn't work.
func TestSecondNetwork(t *testing.T) {
	k := wire.NewClusterKey()
	sc, cc, err := k.TLS()
	if err != nil {
		t.Fatal(err)
	}
	caller := wire.NewCaller(cc)
	defer caller.Close()
	server := func(name string) *Server {
		c := config(t)
		c.Name, c.Remote = name, wire.NewRemote(caller, nil)
		s, err := New(c)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	a, b := server("a"), server("b")
	listen := func(n *atomic.Int32) (string, func()) {
		mux, l := http.NewServeMux(), (net.Listener)(nil)
		a.Register(mux)
		if l, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		s := wire.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); mux.ServeHTTP(w, r) }), sc, nil, slog.New(slog.DiscardHandler))
		return l.Addr().String(), func() { s.Close() }
	}
	var n1, n2 atomic.Int32
	first, stop1 := listen(&n1)
	defer stop1()
	second, stop2 := listen(&n2)
	defer stop2()
	n := 0
	fetch := func(second string, on1, on2 int32) {
		t.Helper()
		n++
		data := fmt.Appendf(nil, "chunk %d", n)
		h := meta.Hash(chunkstore.Sum(data))
		if _, err := a.put(h, data, false, ""); err != nil {
			t.Fatal(err)
		}
		n1.Store(0)
		n2.Store(0)
		got, _, err := b.fetch(t.Context(), h, meta.Address{ID: "a", Addr: first}, second)
		if err != nil || string(got) != string(data) {
			t.Fatalf("%q %v", got, err)
		}
		if n1.Load() != on1 || n2.Load() != on2 {
			t.Errorf("asked %d times on the first network and %d on the second, not %d and %d", n1.Load(), n2.Load(), on1, on2)
		}
	}
	fetch(second, 1, 0) // b isn't on it
	b.cfg.Second = "x"
	fetch(second, 0, 1)
	fetch("", 1, 0) // a isn't
	// What isn't there is no fault of the network.
	if _, _, err := b.fetch(t.Context(), meta.Hash{1}, meta.Address{ID: "a", Addr: first}, second); err == nil {
		t.Error("got what isn't there")
	}
	fetch(second, 0, 1)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	l.Close()
	fetch(dead, 1, 0)
	if !time.Now().Before(b.without[dead]) {
		t.Error("it will be tried again for each chunk")
	}
	b.without[second] = time.Now().Add(time.Minute)
	fetch(second, 1, 0)
	b.without[second] = time.Now()
	fetch(second, 0, 1) // it is tried again later

	// What a chunk server fetches isn't counted as read, what a client does is.
	if x := a.traffic(); x.Reads != 0 || x.Read != 0 {
		t.Errorf("%d reads counted", x.Reads)
	}
	data := []byte("read by a client")
	h := meta.Hash(chunkstore.Sum(data))
	if _, err := wire.NewRemote(caller, nil).PutChunk(t.Context(), meta.Address{ID: "a", Addr: first}, h, data, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := wire.FetchChunk(t.Context(), caller, first, h); err != nil {
		t.Fatal(err)
	}
	if x, n := a.traffic(), uint64(len(data)); x.Reads != 1 || x.Read != n || x.Writes != 1 || x.Written != n || x.Instance == "" || x.Uptime <= 0 {
		t.Errorf("%+v", x)
	}
}

// Compressed chunks stay so on the way between servers and to clients.
func TestPackedOnTheWay(t *testing.T) {
	k := wire.NewClusterKey()
	sc, cc, err := k.TLS()
	if err != nil {
		t.Fatal(err)
	}
	server := func(name string) (*Server, string) {
		call := wire.NewCaller(cc)
		t.Cleanup(call.Close)
		c := config(t)
		c.Name, c.Remote = name, wire.NewRemote(call, nil)
		s, err := New(c)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		mux := http.NewServeMux()
		s.Register(mux)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		w := wire.Serve(l, mux, sc, nil, slog.New(slog.DiscardHandler))
		t.Cleanup(func() { w.Close() })
		return s, l.Addr().String()
	}
	a, addrA := server("a")
	b, addrB := server("b")
	caller := wire.NewCaller(cc)
	defer caller.Close()
	remote := wire.NewRemote(caller, nil)

	n := 0
	chunk := func() (meta.Hash, []byte, []byte) {
		n++
		data := []byte(strings.Repeat(fmt.Sprintf("chunk %d ", n), 500))
		return meta.Hash(chunkstore.Sum(data)), data, chunkstore.Pack(data)
	}
	stored := func(s *Server, h meta.Hash, want bool) {
		t.Helper()
		if _, packed, err := s.get(h); err != nil || packed != want {
			t.Errorf("%s has it compressed: %v, %v", s.cfg.Name, packed, err)
		}
	}
	same := func(from *Server, addr string, h meta.Hash, want []byte) {
		t.Helper()
		if got, err := remote.GetChunk(t.Context(), meta.Address{ID: from.cfg.Name, Addr: addr}, h); err != nil || !bytes.Equal(got, want) {
			t.Errorf("read from %s: %d bytes, %v", from.cfg.Name, len(got), err)
		}
	}
	copyTo := func(to, from *Server, addr string, h meta.Hash) {
		t.Helper()
		got, packed, err := to.fetch(t.Context(), h, meta.Address{ID: from.cfg.Name, Addr: addr}, "")
		if err == nil {
			_, err = to.put(h, got, packed, "")
		}
		if err != nil {
			t.Error(err)
		}
	}

	h, data, packed := chunk()
	if _, err := remote.PutChunk(t.Context(), meta.Address{ID: "a", Addr: addrA}, h, data, packed); err != nil {
		t.Fatal(err)
	}
	stored(a, h, true)
	same(a, addrA, h, data)
	if x := a.traffic(); x.Written != uint64(len(packed)) || x.Read != uint64(len(packed)) {
		t.Errorf("%d written and %d read, for %d compressed", x.Written, x.Read, len(packed))
	}
	copyTo(b, a, addrA, h)
	stored(b, h, true)
	// Whoever sends it can say which disk it is for.
	for _, d := range a.disks {
		for range 4 {
			h, data, packed := chunk()
			rc, err := remote.PutChunk(t.Context(), meta.Address{ID: "a", Addr: addrA, Disk: d.st.ID()}, h, data, packed)
			if err != nil || rc.Copy.Disk != d.st.ID() {
				t.Fatalf("on disk %s, not %s: %v", rc.Copy.Disk, d.st.ID(), err)
			}
			same(a, addrA, h, data)
		}
	}
	// One that doesn't get smaller is sent and kept as it is.
	noise := make([]byte, 5000)
	rand.Read(noise)
	h = meta.Hash(chunkstore.Sum(noise))
	if _, err := remote.PutChunk(t.Context(), meta.Address{ID: "a", Addr: addrA}, h, noise, chunkstore.Pack(noise)); err != nil {
		t.Fatal(err)
	}
	stored(a, h, false)
	same(a, addrA, h, noise)
	copyTo(b, a, addrA, h)
	stored(b, h, false)

	// It is sent once, and the first server passes it on.
	d, addrD := server("d")
	all := []meta.Address{{ID: "a", Addr: addrA}, {ID: "b", Addr: addrB}, {ID: "d", Addr: addrD}}
	for _, packs := range []bool{true, false} {
		h, data, packed := chunk()
		if !packs {
			packed = nil
		}
		l := slices.Clone(all)
		l[1].Disk = b.disks[len(b.disks)-1].st.ID()
		rcs, err := remote.PassChunk(t.Context(), l, h, data, packed)
		if err != nil || len(rcs) != 3 || rcs[1].Copy.Disk != l[1].Disk {
			t.Fatal(rcs, err)
		}
		for n, s := range []*Server{a, b, d} {
			same(s, all[n].Addr, h, data)
			if ok, err := s.disk(rcs[n].Copy.Disk).st.Has(h, rcs[n].Copy.Stamp); !ok || err != nil {
				t.Errorf("the receipt of %s is for something else: %v", s.cfg.Name, err)
			}
			if packs {
				stored(s, h, true)
			}
		}
	}
	// What got no further is told.
	h, data, _ = chunk()
	l := slices.Clone(all)
	l[1].Addr = "127.0.0.1:1"
	if rcs, err := remote.PassChunk(t.Context(), l, h, data, nil); err == nil || len(rcs) != 1 || rcs[0].Copy.Server != "a" {
		t.Error("one can't be reached:", rcs, err)
	}
	l[1] = meta.Address{ID: "other", Addr: addrB}
	if rcs, err := remote.PassChunk(t.Context(), l, h, data, nil); err == nil || len(rcs) != 1 {
		t.Error("one is another than was meant:", rcs, err)
	}
	if rcs, err := remote.PassChunk(t.Context(), all, h, []byte("something else"), nil); err == nil || len(rcs) != 0 {
		t.Error("content that isn't of that hash:", rcs, err)
	}
}

// Part of a chunk goes over the network with its checksums, and damage on the
// disk is found there.
func TestPartOnTheWay(t *testing.T) {
	k := wire.NewClusterKey()
	sc, cc, err := k.TLS()
	if err != nil {
		t.Fatal(err)
	}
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
	w := wire.Serve(l, mux, sc, nil, slog.New(slog.DiscardHandler))
	defer w.Close()
	caller := wire.NewCaller(cc)
	defer caller.Close()
	remote, at := wire.NewRemote(caller, nil), meta.Address{Addr: l.Addr().String()}

	noise := make([]byte, 1<<20)
	rand.Read(noise)
	text := []byte(strings.Repeat("the same again, ", 1<<16))[:1<<20-5]
	for _, data := range [][]byte{noise, text} {
		h := meta.Hash(chunkstore.Sum(data))
		if _, err := s.put(h, data, false, ""); err != nil {
			t.Fatal(err)
		}
		for _, r := range [][2]int{{0, 1}, {5000, 4096}, {300_000, 200_000}, {len(data) - 1, 4096}, {0, 1 << 20}} {
			p, err := remote.GetPart(t.Context(), at, h, r[0], r[1])
			if err != nil {
				t.Fatal(r, err)
			}
			from, to := chunkstore.Blocks(r[0], r[1], len(data))
			if p.Off != from || p.Size != len(data) || !bytes.Equal(p.Data, data[from:to]) {
				t.Errorf("%v: %d bytes from %d of %d", r, len(p.Data), p.Off, p.Size)
			}
		}
		// What isn't there is no reason to give up the disk.
		for range 10 {
			if _, err := remote.GetPart(t.Context(), at, h, 2<<20, 1); err == nil {
				t.Error("there is something beyond the end")
			}
		}
		if s.disks[0].bad.Load() != 0 {
			t.Error("the disk is taken for a failing one")
		}
	}
	if _, err := remote.GetPart(t.Context(), at, meta.Hash{1}, 0, 1); err == nil {
		t.Error("a chunk that isn't there was read")
	}

	h := meta.Hash(chunkstore.Sum(noise))
	for _, d := range s.disks { // damage it, wherever it is
		packs, _ := filepath.Glob(filepath.Join(d.path, "packs", "*.pack"))
		for _, f := range packs {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if i := bytes.Index(b, noise[500_000:500_100]); i >= 0 {
				b[i] ^= 1
				if err := os.WriteFile(f, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if _, err := remote.GetPart(t.Context(), at, h, 500_000, 4096); err == nil {
		t.Error("a damaged part was read")
	}
	if p, err := remote.GetPart(t.Context(), at, h, 100_000, 4096); err != nil || !p.Good(h) {
		t.Error("another part can't be read any more:", err)
	}
}
