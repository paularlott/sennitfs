package client

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

func TestHere(t *testing.T) {
	var x here
	for addr, want := range map[string]bool{"127.0.0.1:7700": true, "[::1]:7700": true, "192.0.2.1:7700": false, "": false, "nonsense": false} {
		if x.is(addr) != want {
			t.Errorf("%q is this machine: %v", addr, !want)
		}
	}
	for n := 0; !x.is("localhost:7700"); n++ {
		if n == 200 {
			t.Fatal("localhost isn't here")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A copy here is read first, wherever it is in the list.
	c := &Client{}
	servers := map[string]string{"a": "192.0.2.1:1", "b": "192.0.2.2:1", "c": "127.0.0.1:1"}
	for range 50 {
		if l := c.order([]meta.Copy{{Server: "a"}, {Server: "c"}, {Server: "b"}}, servers); len(l) != 3 || l[0].Server != "c" {
			t.Fatalf("they are read in this order: %v", l)
		}
	}
	c.slow.note("c") // it hangs
	for range 50 {
		if l := c.order([]meta.Copy{{Server: "a"}, {Server: "c"}, {Server: "b"}, {Server: "gone"}}, servers); len(l) != 3 || l[2].Server != "c" {
			t.Fatalf("they are read in this order: %v", l)
		}
	}
}

// Memory counts what it takes for blocks, and gives up those not used for longest.
func TestCacheBlocks(t *testing.T) {
	c := newChunkCache(1 << 20)
	h, b := randomChunk(4096)
	for n := range 1000 {
		c.putBlock(h, n, b)
		if c.size > c.max {
			t.Fatalf("%d bytes in memory for %d", c.size, c.max)
		}
		if c.block(h, 0) == nil {
			t.Fatal("the one that is used is gone")
		}
	}
	if c.block(h, 5) != nil || c.block(h, 999) == nil || c.has(h) || c.get(h) != nil {
		t.Error("it has other blocks than it should")
	}
	if n := len(c.m); n > 1<<20/4096 || n < 200 {
		t.Errorf("%d blocks in memory", n)
	}
}

func TestCacheAge(t *testing.T) {
	c := newChunkCache(1 << 20)
	go c.tidy(t.Context(), 300*time.Millisecond)
	c.putBlock(meta.Hash{1}, 0, make([]byte, 4096))
	c.putBlock(meta.Hash{2}, 0, make([]byte, 4096))
	for range 30 { // the second one is in use
		time.Sleep(20 * time.Millisecond)
		if c.block(meta.Hash{2}, 0) == nil {
			t.Fatal("what was used just now is gone")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) != 1 || c.lru.Len() != 1 || c.size != 4096+cachedRoom {
		t.Fatalf("%d are left, %d bytes", len(c.m), c.size)
	}
}

// Reads anywhere in a file aren't taken for reading in order, also when it is so
// small that they are all near each other, and several programs reading in order
// at once, each some reads ahead of itself, are.
func TestInOrder(t *testing.T) {
	const cs = 1 << 20
	size := int64(24 * cs)
	l := newLarge(&Client{mem: &memory{}, cfg: Config{CacheBytes: 128 << 20}})
	r := &meta.PiecesReply{Inode: &meta.Inode{Size: uint64(size)}}
	for ino, sizes := range [][]int{{4 << 10}, {16 << 10}, {4 << 10, 8 << 10, 64 << 10}} {
		whole := 0
		for range 20_000 {
			n := sizes[rand.IntN(len(sizes))]
			if !l.read(uint64(10+ino), rand.Int64N(size/4096-16)*4096, n, cs, r) {
				whole++
			}
		}
		t.Log(sizes, whole)
		if whole > 1000 {
			t.Errorf("%d of 20000 reads of %d bytes here and there would get whole chunks", whole, sizes)
		}
	}
	const n = 128 << 10
	few := 0
	for at := int64(0); at < size/2; at += 4 * n {
		for _, k := range rand.Perm(4) { // as the kernel sends some at once
			for _, from := range []int64{0, size / 2} {
				if l.read(2, from+at+int64(k)*n, n, cs, r) {
					few++
				}
			}
		}
	}
	if few > 20 {
		t.Errorf("%d reads in order would get only what they ask for", few)
	}
	// Backwards is in order too, and so are reads that overlap. The same place again
	// and again isn't.
	const k = 16 << 10
	for name, x := range map[string]struct {
		at    func(n int64) int64
		whole bool
	}{
		"backwards":   {func(n int64) int64 { return size - (n+1)*k }, true},
		"overlapping": {func(n int64) int64 { return n * k / 2 }, true},
		"the same":    {func(n int64) int64 { return 5 * cs }, false},
		"the start":   {func(n int64) int64 { return 0 }, false},
		"two places":  {func(n int64) int64 { return 5*cs + n%2*3*k }, false},
	} {
		l, whole := newLarge(l.c), 0
		for n := range int64(200) {
			if !l.read(3, x.at(n), k, cs, r) {
				whole++
			}
		}
		if x.whole && whole < 150 || !x.whole && whole > 0 {
			t.Errorf("%s: %d of 200 reads would get whole chunks", name, whole)
		}
	}
}

func TestSlowRecovers(t *testing.T) {
	c := &Client{}
	at := []meta.Copy{{Server: "a"}, {Server: "b"}}
	servers := map[string]string{"a": "192.0.2.1:1", "b": "192.0.2.2:1"}
	c.slow.note("a")
	c.slow.m["a"] = time.Now().Add(-slowFor - time.Second)
	for range 200 {
		if c.order(at, servers)[0].Server == "a" {
			return
		}
	}
	t.Error("a server that was slow once is asked last for ever")
}
