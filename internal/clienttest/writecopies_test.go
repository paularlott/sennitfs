package clienttest

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A write waits for the write copies, and the master is told of the chunks that
// are to have more.
func TestWriteCopies(t *testing.T) {
	c, cl, two := setup(t)
	var mu sync.Mutex
	var short []meta.Hash
	session := uint64(0)
	c.State.OnShort = func(l []meta.Short) {
		mu.Lock()
		defer mu.Unlock()
		for _, x := range l {
			short = append(short, x.Hash)
			session = x.Session
		}
	}
	told := func() []meta.Hash { mu.Lock(); defer mu.Unlock(); l := short; short = nil; return l }
	make := func(name string, copies, writes int) *meta.Bucket {
		b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: name, Copies: copies, WriteCopies: writes})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	on := func(data string) (n int, h meta.Hash) {
		h = meta.Hash(chunkstore.Sum([]byte(data)))
		c.State.View(func(v *meta.View) error {
			if x, ok := v.Chunk(h); ok {
				n = len(x.Copies)
			}
			return nil
		})
		return n, h
	}
	for _, x := range []struct{ copies, writes, want int }{{3, 0, 3}, {3, 3, 3}, {3, 2, 2}, {4, 1, 1}, {1, 2, 1}, {2, 2, 2}} {
		name := string(rune('a'+x.copies)) + "-" + string(rune('a'+x.writes)) + "-x"
		b := make(name, x.copies, x.writes)
		put(t, cl, b, "f", []byte(name))
		n, h := on(name)
		if n != x.want || b.Writes() != x.want {
			t.Errorf("%+v: %d copies, Writes says %d", x, n, b.Writes())
		}
		if l := told(); slices.Contains(l, h) != (x.want < x.copies) || len(l) > 1 {
			t.Errorf("%+v: told of %v", x, l)
		}
	}

	// Content that is there already, with fewer copies than this one is to have.
	put(t, cl, two, "g", []byte("shared"))
	late := make("late", 4, 2)
	put(t, cl, late, "g", []byte("shared"))
	if n, h := on("shared"); n != 2 || !slices.Equal(told(), []meta.Hash{h}) {
		t.Error("shared content:", n)
	}
	strict := make("strict", 4, 4)
	put(t, cl, strict, "g", []byte("shared"))
	if n, _ := on("shared"); n != 4 || len(told()) != 0 {
		t.Error("where all are to be there at once:", n)
	}

	// Fewer receipts than write copies, two on one machine, and enough.
	i := put(t, cl, late, "h", nil)
	h := meta.Hash{1}
	at := func(server string, n byte) meta.Receipt {
		return meta.Receipt{Hash: h, Copy: meta.Copy{Server: server, Stamp: meta.Stamp{n}}}
	}
	for _, x := range []struct {
		rs   []meta.Receipt
		code meta.Code
	}{{nil, meta.NeedChunks}, {[]meta.Receipt{at("s1", 1)}, meta.NeedChunks}, {[]meta.Receipt{at("s1", 2), at("s1", 3)}, meta.NeedChunks},
		{[]meta.Receipt{at("s1", 4), at("s2", 5)}, meta.OK}} {
		told()
		want(t, cl.Do(t.Context(), "patch", &meta.Patch{Ino: i.Ino, Receipts: x.rs, Ticket: time.Now().UnixNano(), Swaps: []meta.Swap{{New: h, Size: 5}}}, nil), x.code)
		if len(told()) > 0 != (x.code == meta.OK) {
			t.Error("told of something, or not, after", x.code)
		}
	}
	if _, err := cl.UpdateBucket(t.Context(), &meta.UpdateBucket{Name: "late", Copies: 4, WriteCopies: 3}); err != nil {
		t.Fatal(err)
	}
	// A clone of what is on two machines, where three are asked for.
	var f meta.FirstIno
	want(t, cl.Do(t.Context(), "inos", &meta.Inos{Count: 1}, &f), meta.OK)
	var out meta.Copied
	want(t, cl.Do(t.Context(), "copy", &meta.CopyFiles{Items: []meta.CopyItem{{Ino: f.First, Parent: late.Root, Name: "clone", From: i.Ino}}}, &out), meta.OK)
	if len(out.Not) != 1 || out.Not[0].Code != meta.NeedChunks {
		t.Errorf("a clone with too few copies: %+v", out)
	}
	if _, err := cl.UpdateBucket(t.Context(), &meta.UpdateBucket{Name: "late", Copies: 4, WriteCopies: 2}); err != nil {
		t.Fatal(err)
	}

	c.State.View(func(v *meta.View) error {
		if !slices.ContainsFunc(v.Sessions(), func(s *meta.Session) bool { return s.ID == session }) {
			t.Error("told of session", session)
		}
		return nil
	})

	// Changing one number leaves the other.
	for _, x := range []struct{ copies, writes, want int }{{4, 0, 2}, {2, 0, 2}, {1, 0, 1}, {3, 0, 2}, {3, 3, 3}, {5, 0, 3}} {
		b, err := cl.UpdateBucket(t.Context(), &meta.UpdateBucket{Name: "late", Copies: x.copies, WriteCopies: x.writes})
		if err != nil || b.Copies != x.copies || b.Writes() != x.want {
			t.Errorf("%+v: %+v, %v", x, b, err)
		}
	}
	// One made without a number waits for all.
	if b, err := cl.UpdateBucket(t.Context(), &meta.UpdateBucket{Name: "files", Copies: 3}); err != nil || b.Writes() != 3 {
		t.Error(b, err)
	}
	for _, w := range []int{-1, 10} {
		if _, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "wrong", Copies: 3, WriteCopies: w}); meta.CodeOf(err) != meta.Invalid {
			t.Error(w, err)
		}
		if _, err := cl.UpdateBucket(t.Context(), &meta.UpdateBucket{Name: "late", Copies: 3, WriteCopies: w}); meta.CodeOf(err) != meta.Invalid {
			t.Error(w, err)
		}
	}
}

// A large chunk is sent once, and passed on. When that doesn't work it still gets
// to as many servers.
func TestPassedOn(t *testing.T) {
	c, cl, _ := setup(t)
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "three", Copies: 3, ChunkSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	for n, fail := range []string{"", "pass:", "put:"} {
		passed, failed := 0, 0
		c.Fail = func(what string) error {
			mu.Lock()
			defer mu.Unlock()
			if strings.HasPrefix(what, "pass:") {
				passed++
			}
			if fail != "" && strings.HasPrefix(what, fail) && failed == 0 {
				failed++
				return errors.New("failed by the test")
			}
			return nil
		}
		for _, size := range []int{100, 200_000} {
			passed, failed = 0, 0
			data := bytes.Repeat([]byte{byte(n + 1), byte(size)}, size/2)
			put(t, cl, b, fmt.Sprint(n, size), data)
			mu.Lock()
			if (passed > 0) != (size > 100 && fail != "put:") {
				t.Errorf("%q, %d bytes: passed on %d times", fail, size, passed)
			}
			mu.Unlock()
			c.State.View(func(v *meta.View) error {
				if x, ok := v.Chunk(meta.Hash(chunkstore.Sum(data))); !ok || len(x.Copies) != 3 {
					t.Errorf("%q, %d bytes: %+v", fail, size, x)
				}
				return nil
			})
		}
	}
}
