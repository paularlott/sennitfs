package chunkstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/s2"
)

func text(n, size int) []byte {
	var b []byte
	for i := 0; len(b) < size; i++ {
		b = fmt.Appendf(b, "line %d of text %d\n", i, n)
	}
	return b[:size]
}

func TestPack(t *testing.T) {
	noise, _ := random(1 << 20)
	for _, b := range [][]byte{nil, []byte("short"), text(1, packMin-1), noise, noise[:5000]} {
		if Pack(b) != nil {
			t.Errorf("%d bytes were compressed that it does nothing for", len(b))
		}
	}
	for _, size := range []int{packMin, 5000, 1 << 20, MaxSize} {
		b := text(1, size)
		p := Pack(b)
		if p == nil || len(p) >= size || cap(p) > size {
			t.Fatalf("%d bytes became %d", size, len(p))
		}
		if back, err := Unpack(p); err != nil || !bytes.Equal(back, b) {
			t.Fatalf("%d bytes didn't come back: %v", size, err)
		}
	}
	// What claims to be large isn't made room for.
	for _, b := range [][]byte{nil, {1}, []byte("nonsense"), s2.Encode(nil, make([]byte, MaxSize+1))} {
		if _, err := Unpack(b); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%.20q: %v", b, err)
		}
	}
}

func layout(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, idName))
	check(t, err)
	return strings.Fields(string(b))[1]
}

func TestPacked(t *testing.T) {
	dir, o := t.TempDir(), options()
	o.PackSize = 20 << 10
	s := open(t, dir, o)
	id := s.ID()
	plain := text(0, 5000)
	put(t, s, plain)
	// As a version left it that knew nothing of compressed chunks.
	check(t, s.Close())
	check(t, writeID(dir, id, layoutOld))
	s = open(t, dir, o)
	if l := layout(t, dir); l != layoutName {
		t.Errorf("that version would open this %q and take chunks for damage", l)
	}
	wantGet(t, s, Sum(plain), nil)

	var hs []Hash
	var sts []Stamp
	used := uint64(len(plain))
	for i := 1; i <= 400; i++ {
		b := text(i, 5000)
		p, h := Pack(b), Sum(b)
		st, err := s.PutPacked(h, p)
		check(t, err)
		hs, sts, used = append(hs, h), append(sts, st), used+uint64(len(p))
	}
	wantUsage(t, s, 401, used)

	// The same content is the same chunk, however it comes.
	put(t, s, text(1, 5000))
	_, err := s.PutPacked(Sum(plain), Pack(plain))
	check(t, err)
	wantUsage(t, s, 401, used)

	if _, err := s.PutPacked(Sum(plain), Pack(text(7, 5000))); !errors.Is(err, ErrMismatch) {
		t.Errorf("other content: %v", err)
	}
	if _, err := s.PutPacked(Sum(plain), []byte("nonsense")); !errors.Is(err, ErrMismatch) {
		t.Errorf("nonsense: %v", err)
	}

	all := func(what string) {
		t.Helper()
		for i, h := range hs {
			if i%3 > 0 {
				continue
			}
			want := text(i+1, 5000)
			if b, err := s.Get(h); err != nil || !bytes.Equal(b, want) {
				t.Fatalf("%s: chunk %d: %v", what, i, err)
			}
			b, packed, err := s.GetPacked(h)
			if err != nil || !packed || !bytes.Equal(b, Pack(want)) || cap(b) == len(b) {
				t.Fatalf("%s: chunk %d: packed %v, %v", what, i, packed, err)
			}
		}
		if b, packed, err := s.GetPacked(Sum(plain)); err != nil || packed || !bytes.Equal(b, plain) {
			t.Fatalf("%s: the one that isn't compressed: packed %v, %v", what, packed, err)
		}
	}
	for i := range hs {
		if i%3 > 0 {
			check(t, s.Delete(hs[i], sts[i]))
		}
	}
	was := len(s.packs)
	check(t, s.Reclaim(context.Background()))
	if len(s.packs) > was/2 {
		t.Fatal("nothing was compacted, so this tests nothing")
	}
	all("compacted")
	check(t, s.Close())
	s = open(t, dir, o)
	all("opened again")
	check(t, s.Close())
	check(t, os.RemoveAll(filepath.Join(dir, indexName)))
	s = open(t, dir, o)
	all("index made again")
	if s.ID() != id {
		t.Error("it has another id")
	}

	// Damage is found, reported, and repaired by storing it again.
	damage(t, s, hs[0], 100)
	wantGet(t, s, hs[0], ErrCorrupt)
	if _, _, err := s.GetPacked(hs[0]); !errors.Is(err, ErrCorrupt) {
		t.Errorf("damaged: %v", err)
	}
	_, err = s.PutPacked(hs[0], Pack(text(1, 5000)))
	check(t, err)
	all("repaired")
}
