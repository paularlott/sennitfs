package chunkstore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/s2"
)

func options() Options { return Options{PackSize: 200 << 10, FlushEvery: time.Hour, MinFree: 1} }

func open(t testing.TB, dir string, o Options) *store {
	t.Helper()
	s, err := Open(dir, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s.(*store)
}

func random(size int) ([]byte, Hash) {
	b := make([]byte, size)
	for i := 0; i+8 <= size; i += 8 {
		v := rand.Uint64()
		for j := range 8 {
			b[i+j] = byte(v >> (8 * j))
		}
	}
	return b, Sum(b)
}

func put(t testing.TB, s Store, data []byte) Stamp {
	t.Helper()
	st, err := s.Put(Sum(data), data)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// putEither stores half of what it gets compressed, always the same half.
func putEither(s Store, h Hash, data []byte) (Stamp, error) {
	if h[0]&1 == 0 {
		return s.Put(h, data)
	}
	return s.PutPacked(h, s2.Encode(nil, data))
}

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantGet(t testing.TB, s Store, h Hash, want error) {
	t.Helper()
	b, err := s.Get(h)
	if !errors.Is(err, want) || err == nil && Sum(b) != h {
		t.Fatalf("Get %v: got %v, want %v", h, err, want)
	}
}

func wantUsage(t testing.TB, s Store, chunks int64, used uint64) {
	t.Helper()
	u, err := s.Usage()
	check(t, err)
	if u.Chunks != chunks || u.Used != used || u.Total == 0 || u.Free > u.Total {
		t.Fatalf("usage %+v, want %d chunks and %d bytes", u, chunks, used)
	}
}

func listAll(t testing.TB, s Store, page int) (all []Info) {
	t.Helper()
	var after Hash
	for {
		l, err := s.List(after, page)
		check(t, err)
		if len(l) == 0 {
			return all
		}
		all = append(all, l...)
		after = l[len(l)-1].Hash
	}
}

func TestParse(t *testing.T) {
	h, st := Sum([]byte("x")), newStamp()
	if got, err := ParseHash(h.String()); err != nil || got != h {
		t.Fatal(got, err)
	}
	if got, err := ParseStamp(st.String()); err != nil || got != st {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"", "ab", strings.Repeat("g", 64), h.String() + "00"} {
		if _, err := ParseHash(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

func TestBasics(t *testing.T) {
	for _, every := range []time.Duration{0, 10 * time.Millisecond} {
		o := options()
		o.FlushEvery = every
		s := open(t, t.TempDir(), o)
		b, h := random(5000)
		wantGet(t, s, h, ErrNotFound)
		x := put(t, s, b)
		y := put(t, s, b)
		if x == y {
			t.Fatal("two copies have one stamp")
		}
		wantUsage(t, s, 1, 5000)
		check(t, s.Delete(h, x))
		check(t, s.Delete(h, x))
		wantGet(t, s, h, nil)
		for st, want := range map[Stamp]bool{x: false, y: true} {
			if ok, err := s.Has(h, st); err != nil || ok != want {
				t.Fatal(ok, err)
			}
		}
		check(t, s.Delete(h, y))
		wantGet(t, s, h, ErrNotFound)
		wantUsage(t, s, 0, 0)
		put(t, s, nil)
		wantGet(t, s, Sum(nil), nil)
		big, h := random(MaxSize)
		put(t, s, big)
		wantGet(t, s, h, nil)
		if _, err := s.Put(h, append(big, 1)); !errors.Is(err, ErrTooLarge) {
			t.Fatal(err)
		}
		if _, err := s.Put(h, b); !errors.Is(err, ErrMismatch) {
			t.Fatal(err)
		}
		if _, err := Open(s.dir, o); !errors.Is(err, ErrLocked) {
			t.Fatal(err)
		}
		check(t, s.Close())
		if _, err := s.Get(h); !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
	}
}

func TestDirectory(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, options())
	id := s.ID()
	s.Close()
	if s = open(t, dir, options()); s.ID() != id {
		t.Fatal("the id changed")
	}
	s.Close()
	check(t, os.Remove(filepath.Join(dir, idName)))
	if _, err := Open(dir, options()); err == nil {
		t.Fatal("gave chunks another disk's id")
	}
}

// crash is a copy of the disk as a killed process would leave it now.
func crash(t testing.TB, s *store) string {
	t.Helper()
	to := t.TempDir()
	check(t, s.db.Checkpoint(filepath.Join(to, indexName)))
	b, err := os.ReadFile(filepath.Join(s.dir, idName))
	check(t, err)
	check(t, os.WriteFile(filepath.Join(to, idName), b, 0o600))
	check(t, os.CopyFS(filepath.Join(to, packsName), os.DirFS(filepath.Join(s.dir, packsName))))
	return to
}

type model map[Hash]map[Stamp]bool

func (m model) same(t testing.TB, s *store, data map[Hash][]byte) {
	t.Helper()
	want, used := 0, uint64(0)
	for h, st := range m {
		want += len(st)
		if used += uint64(len(data[h])); h[0]&1 == 1 { // see putEither
			used += uint64(len(s2.Encode(nil, data[h])) - len(data[h]))
		}
		wantGet(t, s, h, nil)
	}
	l := listAll(t, s, 7)
	for i, x := range l {
		if !m[x.Hash][x.Stamp] {
			t.Fatalf("lists %v %v, which isn't there", x.Hash, x.Stamp)
		}
		if i > 0 && slices.Compare(l[i-1].Hash[:], x.Hash[:]) > 0 {
			t.Fatal("not in order")
		}
	}
	if len(l) != want {
		t.Fatalf("lists %d stamps, not %d", len(l), want)
	}
	wantUsage(t, s, int64(len(m)), used)
}

// TestAgainstModel does things at random, and now and then opens the store
// again: after closing it, as a killed process leaves it, or without its index.
func TestAgainstModel(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 2))
			dir := t.TempDir()
			o := options()
			if seed%2 == 0 {
				o.FlushEvery = 0
			}
			s := open(t, dir, o)
			m, data := model{}, map[Hash][]byte{}
			var hashes []Hash
			for step := range 700 {
				k := r.IntN(100)
				if testing.Verbose() && k >= 94 {
					t.Log(step, k)
				}
				switch {
				case k < 50:
					b, h := random(r.IntN(6000))
					if len(hashes) > 0 && r.IntN(4) == 0 {
						h = hashes[r.IntN(len(hashes))]
						b = data[h]
					}
					st, err := putEither(s, h, b)
					check(t, err)
					if m[h] == nil {
						m[h] = map[Stamp]bool{}
						hashes = append(hashes, h)
					}
					m[h][st], data[h] = true, b
				case k < 94 && len(hashes) > 0:
					h := hashes[r.IntN(len(hashes))]
					for st := range m[h] {
						check(t, s.Delete(h, st))
						if delete(m[h], st); len(m[h]) == 0 {
							delete(m, h)
						}
						break
					}
				case k < 95:
					check(t, s.Reclaim(context.Background()))
				case k < 97:
					check(t, s.db.Flush())
					check(t, s.flushNow())
				case k == 97:
					check(t, s.Close())
					s = open(t, dir, o)
				case k == 98:
					// The index lacks what wasn't written out.
					dir = crash(t, s)
					s.Close()
					s = open(t, dir, o)
				case k == 99:
					check(t, s.Close())
					check(t, os.RemoveAll(filepath.Join(dir, indexName)))
					s = open(t, dir, o)
				}
				if step%50 == 0 {
					m.same(t, s, data)
				}
			}
			m.same(t, s, data)
			check(t, s.Reclaim(context.Background()))
			m.same(t, s, data)
			var size, live int64
			for _, p := range s.packs {
				size, live = size+p.size, live+s.needed(p)
			}
			if size > 2*live+2*o.PackSize+64<<10 {
				t.Fatalf("%d bytes take %d", live, size)
			}
		})
	}
}

// TestPowerCut takes away what wasn't flushed, in part and out of order, and
// expects all the rest, and nothing that can't be read.
func TestPowerCut(t *testing.T) {
	for seed := range uint64(30) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 3))
			o := options()
			s := open(t, t.TempDir(), o)
			type made struct {
				h Hash
				s Stamp
			}
			var safe, all []made
			gone := map[made]bool{}
			var mark place
			for i := range 300 {
				b, h := random(r.IntN(5000))
				st, err := putEither(s, h, b)
				check(t, err)
				x := made{h, st}
				all = append(all, x)
				if r.IntN(4) == 0 {
					v := all[r.IntN(len(all))]
					check(t, s.Delete(v.h, v.s))
					gone[v] = true
				}
				switch {
				case i == 100 || i == 180:
					check(t, s.Reclaim(context.Background()))
				case r.IntN(40) == 0:
					check(t, s.db.Flush())
				case r.IntN(40) == 0:
					check(t, s.flushNow())
				}
				s.mu.RLock()
				if mark != s.safe && s.safe == (place{s.cur.id, s.cur.size}) {
					safe = slices.Clone(all)
				}
				mark = s.safe
				s.mu.RUnlock()
			}
			if r.IntN(2) == 0 {
				check(t, s.db.Flush())
			}
			dir := crash(t, s)
			p := filepath.Join(dir, packsName, filepath.Base(s.cur.f.Name()))
			s.Close()
			b, err := os.ReadFile(p)
			check(t, err)
			from := int64(0)
			if s := mark; s.pack != 0 {
				from = s.at
			}
			for at := from; at < int64(len(b)); at += 4096 { // pages that weren't written
				if r.IntN(3) == 0 {
					clear(b[at:min(at+4096, int64(len(b)))])
				}
			}
			if r.IntN(2) == 0 {
				b = b[:from+r.Int64N(int64(len(b))-from+1)]
			}
			check(t, os.WriteFile(p, b, 0o600))
			s = open(t, dir, o)
			for _, x := range safe {
				if gone[x] {
					continue
				}
				if ok, err := s.Has(x.h, x.s); !ok || err != nil {
					t.Fatalf("lost a chunk that was flushed: %v", err)
				}
				wantGet(t, s, x.h, nil)
			}
			for _, i := range listAll(t, s, 100) {
				wantGet(t, s, i.Hash, nil)
			}
			// It is as good as new.
			b, h := random(3000)
			put(t, s, b)
			check(t, s.Close())
			check(t, os.RemoveAll(filepath.Join(dir, indexName)))
			s = open(t, dir, o)
			wantGet(t, s, h, nil)
		})
	}
}

// damage changes a byte of a chunk on the disk.
func damage(t testing.TB, s *store, h Hash, offset int64) {
	t.Helper()
	e, err := s.lookup(s.db, h)
	check(t, err)
	b := []byte{0}
	f := s.packs[e.pack].f
	_, err = f.ReadAt(b, int64(e.at)+offset)
	check(t, err)
	b[0] ^= 0xff
	_, err = f.WriteAt(b, int64(e.at)+offset)
	check(t, err)
}

func TestDamage(t *testing.T) {
	o := options()
	s := open(t, t.TempDir(), o)
	var hs []Hash
	var sts []Stamp
	var data [][]byte
	for range 200 {
		b, h := random(4000)
		hs, data = append(hs, h), append(data, b)
		sts = append(sts, put(t, s, b))
	}
	damage(t, s, hs[5], 2000)
	damage(t, s, hs[7], -80) // its record can't be found either
	wantGet(t, s, hs[5], ErrCorrupt)
	put(t, s, data[5]) // makes it good again
	wantGet(t, s, hs[5], nil)
	damage(t, s, hs[9], 100)
	for i := range 40 {
		if i != 5 && i != 7 && i != 9 {
			check(t, s.Delete(hs[i], sts[i]))
		}
	}
	check(t, s.Reclaim(context.Background()))
	if s.packs[1] != nil {
		t.Fatal("a pack stays for ever because of damage")
	}
	wantGet(t, s, hs[5], nil)
	wantGet(t, s, hs[9], ErrCorrupt)
	if _, err := s.Get(hs[7]); err != nil {
		// Only its head was damaged: either answer is right, silence isn't.
		if !errors.Is(err, ErrCorrupt) {
			t.Fatal(err)
		}
	}
	if ok, err := s.Has(hs[9], sts[9]); !ok || err != nil {
		t.Fatal("a damaged copy has to be reported, not forgotten", err)
	}
	put(t, s, data[9])
	wantGet(t, s, hs[9], nil)
	for _, h := range hs[40:] {
		wantGet(t, s, h, nil)
	}
	// An index that can't be read is made again.
	dir := s.dir
	check(t, s.Close())
	l, _ := filepath.Glob(filepath.Join(dir, indexName, "MANIFEST*"))
	for _, f := range l {
		check(t, os.WriteFile(f, []byte("nonsense"), 0o600))
	}
	s = open(t, dir, o)
	for _, h := range hs[40:] {
		wantGet(t, s, h, nil)
	}
}

// A pack that the index knows and that isn't there is damage: reading what it had
// says so, and doesn't wait for it for ever.
func TestPackMissing(t *testing.T) {
	s := open(t, t.TempDir(), options())
	b, h := random(4000)
	put(t, s, b)
	e, err := s.lookup(s.db, h)
	check(t, err)
	s.mu.Lock()
	p := s.packs[e.pack]
	delete(s.packs, e.pack)
	s.mu.Unlock()
	done := make(chan error, 1)
	go func() { _, err := s.Get(h); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCorrupt) {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it looks for the pack for ever")
	}
	s.mu.Lock()
	s.packs[e.pack] = p
	s.mu.Unlock()
	wantGet(t, s, h, nil)
}

func TestFull(t *testing.T) {
	o := options()
	o.MinFree = 1 << 62
	s := open(t, t.TempDir(), o)
	b, h := random(10)
	if _, err := s.Put(h, b); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
	wantGet(t, s, h, ErrNotFound)
}

// A limit is kept, also while much is stored at once and packs are compacted,
// and what is deleted makes room again.
func TestLimit(t *testing.T) {
	o := options()
	o.Limit = 8 << 20
	dir := t.TempDir()
	s := open(t, dir, o)
	size := func() (n int64) {
		check(t, filepath.Walk(dir, func(_ string, i os.FileInfo, err error) error {
			if err == nil && !i.IsDir() {
				n += i.Size()
			}
			return nil // compacting removes some meanwhile
		}))
		return n
	}
	var mu sync.Mutex
	all := map[Hash]Stamp{}
	fill := func() {
		t.Helper()
		var full atomic.Bool
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				for !full.Load() {
					b, h := random(20_000)
					st, err := putEither(s, h, b)
					if errors.Is(err, ErrFull) {
						full.Store(true)
						return
					} else if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					all[h] = st
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		// What the others had on its way counted as well when the first was
		// refused. One alone fills what that left.
		for {
			b, h := random(20_000)
			st, err := putEither(s, h, b)
			if errors.Is(err, ErrFull) {
				return
			}
			check(t, err)
			all[h] = st
		}
	}
	fill()
	u, err := s.Usage()
	check(t, err)
	if n := size(); n > int64(o.Limit) || u.Used < o.Limit*6/10 || u.Total != o.Limit || u.Free > 100_000 {
		t.Errorf("%d bytes of %d taken, %+v", n, o.Limit, u)
	}
	for round := range 5 {
		k := 0
		for h, st := range all {
			if k++; k%3 != 0 {
				check(t, s.Delete(h, st))
				delete(all, h)
			}
		}
		if u, _ = s.Usage(); u.Free < o.Limit*3/10 {
			t.Errorf("round %d: %+v after deleting most", round, u)
		}
		done := make(chan error)
		go func() { done <- s.Reclaim(context.Background()) }()
		most := int64(0)
		for on := true; on; {
			select {
			case err := <-done:
				check(t, err)
				on = false
			default:
				most = max(most, size())
			}
		}
		fill()
		if most = max(most, size()); most > int64(o.Limit) {
			t.Errorf("round %d: %d bytes taken, with a limit of %d", round, most, o.Limit)
		}
	}
	for h := range all {
		wantGet(t, s, h, nil)
	}
	// With less than there is nothing goes, and nothing is added.
	check(t, s.Close())
	o.Limit = 1 << 20
	s = open(t, dir, o)
	b, h := random(10)
	if _, err := s.Put(h, b); !errors.Is(err, ErrFull) {
		t.Error("stored over the limit:", err)
	}
	if u, err := s.Usage(); err != nil || u.Free != 0 {
		t.Errorf("%+v %v", u, err)
	}
	for h := range all {
		wantGet(t, s, h, nil)
	}
}

// TestConcurrent reads, stores and deletes while packs are compacted.
func TestConcurrent(t *testing.T) {
	s := open(t, t.TempDir(), options())
	stop := make(chan struct{})
	var wg, back sync.WaitGroup
	var n atomic.Int64
	back.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				if err := s.Reclaim(context.Background()); err != nil {
					t.Error(err)
				}
				time.Sleep(time.Millisecond)
			}
		}
	})
	var shared [20][]byte
	for i := range shared {
		shared[i], _ = random(3000)
	}
	for w := range 8 {
		wg.Go(func() {
			type made struct {
				h Hash
				s Stamp
			}
			var mine []made
			for i := range 1500 {
				b, h := random(100 + i%7000)
				if i%3 == 0 {
					b = shared[(i+w)%len(shared)]
					h = Sum(b)
				}
				st, err := s.Put(h, b)
				if err != nil {
					t.Error(err)
					return
				}
				mine = append(mine, made{h, st})
				if len(mine) > 40 {
					x := mine[0]
					mine = mine[1:]
					if _, err := s.Get(x.h); err != nil {
						t.Errorf("get: %v", err)
						return
					}
					if err := s.Delete(x.h, x.s); err != nil {
						t.Error(err)
					}
					n.Add(1)
				}
			}
			for _, x := range mine {
				if ok, err := s.Has(x.h, x.s); !ok || err != nil {
					t.Error("missing", err)
				}
				if _, err := s.Get(x.h); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	back.Wait()
	if len(s.packs) > 12 {
		t.Errorf("%d packs are left", len(s.packs))
	}
}

func TestReclaimStops(t *testing.T) {
	s := open(t, t.TempDir(), options())
	var last Hash
	for i := range 200 {
		b, h := random(5000)
		st := put(t, s, b)
		if i%3 > 0 {
			check(t, s.Delete(h, st))
		} else {
			last = h
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Reclaim(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	wantGet(t, s, last, nil)
}

// TestKill kills a process that is writing, and looks for everything it said
// it had stored.
func TestKill(t *testing.T) {
	if dir := os.Getenv("SENNIT_STORE_WRITER"); dir != "" {
		o := options()
		if os.Getenv("SENNIT_SYNC") != "" {
			o.FlushEvery = 0
		}
		s, err := Open(dir, o)
		if err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		go func() {
			for {
				s.Reclaim(context.Background())
			}
		}()
		out := bufio.NewWriter(os.Stdout)
		var mu sync.Mutex
		for range 4 {
			go func() {
				for i := 0; ; i++ {
					b, h := random(rand.IntN(9000))
					st, err := putEither(s, h, b)
					if err != nil {
						os.Exit(1)
					}
					if i%3 > 0 {
						if err := s.Delete(h, st); err != nil {
							os.Exit(1)
						}
						continue
					}
					mu.Lock()
					fmt.Fprintln(out, h, st)
					out.Flush()
					mu.Unlock()
				}
			}()
		}
		select {}
	}
	for _, sync := range []string{"", "1"} {
		t.Run("sync"+sync, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var told []string
			// More often where the disk is slow, as it is with all tests at once.
			for n := 0; n < 6 || len(told) < 100 && n < 30; n++ {
				cmd := exec.Command(os.Args[0], "-test.run=^TestKill$")
				cmd.Env = append(os.Environ(), "SENNIT_STORE_WRITER="+dir, "SENNIT_SYNC="+sync)
				out, err := cmd.StdoutPipe()
				check(t, err)
				check(t, cmd.Start())
				time.AfterFunc(time.Duration(300+rand.IntN(200))*time.Millisecond, func() { cmd.Process.Kill() })
				b, _ := io.ReadAll(out)
				cmd.Wait()
				lines := strings.Split(string(b), "\n")
				told = append(told, lines[:len(lines)-1]...)
				s := open(t, dir, options())
				for _, l := range told {
					hs, ss, _ := strings.Cut(l, " ")
					h, err := ParseHash(hs)
					check(t, err)
					st, err := ParseStamp(ss)
					check(t, err)
					if ok, err := s.Has(h, st); !ok || err != nil {
						t.Fatalf("%v was stored and isn't there: %v", h, err)
					}
					wantGet(t, s, h, nil)
				}
				check(t, s.Close())
			}
			if len(told) < 100 {
				t.Fatalf("only %d chunks were stored", len(told))
			}
			t.Logf("%d chunks", len(told))
		})
	}
}
