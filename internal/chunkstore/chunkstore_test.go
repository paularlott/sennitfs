package chunkstore

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
)

const testVlogSize = 8 << 20

func testOptions(kind string) Options {
	return Options{Kind: kind, Logger: slog.New(slog.DiscardHandler), valueLogFileSize: testVlogSize}
}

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

// onDisk is the space the directory really takes, whatever sizes files claim.
func onDisk(t testing.TB, dir string) (n int64) {
	t.Helper()
	check(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi, err := d.Info(); err == nil {
			n += fi.Sys().(*syscall.Stat_t).Blocks * 512
		}
		return nil
	}))
	return n
}

// damage changes a byte in the middle of content in a closed store.
func damage(t testing.TB, dir string, content []byte, offset int) {
	t.Helper()
	found := false
	check(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || found {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if i := bytes.Index(b, content); i >= 0 && i+offset >= 0 {
			found = true
			b[i+offset] ^= 0xff
			return os.WriteFile(p, b, 0o600)
		}
		return nil
	}))
	if !found {
		t.Fatal("content not found on disk")
	}
}

func each(t *testing.T, fn func(t *testing.T, o Options)) {
	for _, kind := range []string{KindBadger, KindFiles} {
		for _, sync := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sync=%v", kind, sync), func(t *testing.T) {
				o := testOptions(kind)
				o.Sync = sync
				fn(t, o)
			})
		}
	}
}

func TestBasics(t *testing.T) {
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		s := open(t, dir, o)
		for _, size := range []int{0, 1, valueThreshold - 1, valueThreshold, 1 << 20, MaxSize} {
			data, h := random(size)
			wantGet(t, s, h, ErrNotFound)
			a, b := put(t, s, data), put(t, s, data)
			if a == b {
				t.Fatal("stamps are the same")
			}
			wantUsage(t, s, 1, uint64(size))
			wantGet(t, s, h, nil)
			check(t, s.Delete(h, newStamp()))
			check(t, s.Delete(h, a))
			check(t, s.Delete(h, a))
			wantGet(t, s, h, nil)
			for st, want := range map[Stamp]bool{a: false, b: true} {
				if got, err := s.Has(h, st); err != nil || got != want {
					t.Fatalf("Has: %v %v, want %v", got, err, want)
				}
			}
			wantUsage(t, s, 1, uint64(size))
			check(t, s.Delete(h, b))
			wantGet(t, s, h, ErrNotFound)
			wantUsage(t, s, 0, 0)
			if l := listAll(t, s, 10); len(l) != 0 {
				t.Fatalf("list after deleting: %v", l)
			}
		}
		if _, err := s.Put(Hash{1}, []byte("x")); !errors.Is(err, ErrMismatch) {
			t.Fatal(err)
		}
		big, h := random(MaxSize + 1)
		if _, err := s.Put(h, big); !errors.Is(err, ErrTooLarge) {
			t.Fatal(err)
		}
		check(t, s.Close())
		check(t, s.Close())
		if _, err := s.Get(h); !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
		if err := s.Reclaim(context.Background()); !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
	})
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

func TestListAndReopen(t *testing.T) {
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		s := open(t, dir, o)
		before := time.Now().UnixMilli()
		want := map[Stamp]Info{}
		var used uint64
		for i := range 60 {
			data, h := random(1000 + i)
			used += uint64(len(data))
			for range 1 + i%4 {
				st := put(t, s, data)
				want[st] = Info{Hash: h, Stamp: st, Size: uint32(len(data))}
			}
		}
		verify := func() {
			t.Helper()
			for _, page := range []int{1, 2, 3, 7, 1000} {
				got := listAll(t, s, page)
				if len(got) != len(want) {
					t.Fatalf("page %d: %d entries, want %d", page, len(got), len(want))
				}
				if !slices.IsSortedFunc(got, func(a, b Info) int { return bytes.Compare(a.Hash[:], b.Hash[:]) }) {
					t.Fatal("not in order")
				}
				for _, in := range got {
					if in.StoredAt < before || in.StoredAt > time.Now().UnixMilli() {
						t.Fatalf("stored at %d", in.StoredAt)
					}
					in.StoredAt = 0
					if in != want[in.Stamp] {
						t.Fatalf("got %+v, want %+v", in, want[in.Stamp])
					}
				}
			}
			wantUsage(t, s, 60, used)
		}
		verify()
		id := s.ID()
		check(t, s.Close())
		s = open(t, dir, o)
		if s.ID() != id {
			t.Fatal("the id changed")
		}
		verify()
	})
}

// A process killed while Badger makes or removes a file leaves an empty one.
func TestEmptyFiles(t *testing.T) {
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		s := open(t, dir, o)
		data, h := random(5000)
		put(t, s, data)
		check(t, s.Close())
		sub := map[string]string{KindBadger: badgerName, KindFiles: indexName}[o.Kind]
		for _, name := range []string{"000099.vlog", "00099.mem"} {
			check(t, os.WriteFile(filepath.Join(dir, sub, name), nil, 0o600))
		}
		s = open(t, dir, o)
		wantGet(t, s, h, nil)
	})
}

func TestDirectory(t *testing.T) {
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		s := open(t, dir, o)
		if _, err := Open(dir, o); !errors.Is(err, ErrLocked) {
			t.Fatalf("second open: %v", err)
		}
		check(t, s.Close())

		other := o
		other.Kind = map[string]string{KindBadger: KindFiles, KindFiles: KindBadger}[o.Kind]
		if _, err := Open(dir, other); err == nil {
			t.Fatal("opened as the other kind")
		}
		id := filepath.Join(dir, idName)
		check(t, os.WriteFile(id, nil, 0o600))
		if _, err := Open(dir, o); err == nil {
			t.Fatal("opened with an empty id file")
		}
		check(t, os.Remove(id))
		if _, err := Open(dir, o); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("opened without its id file: %v", err)
		}
	})
}

func TestDamage(t *testing.T) {
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		s := open(t, dir, o)
		data, h := random(100_000)
		a := put(t, s, data)
		after, afterHash := random(100_000)
		put(t, s, after)
		check(t, s.Close())
		damage(t, dir, data, 50_000)

		s = open(t, dir, o)
		wantGet(t, s, h, ErrCorrupt)
		if ok, err := s.Has(h, a); !ok || err != nil {
			t.Fatal("the stamp went", err)
		}
		b := put(t, s, data)
		wantGet(t, s, h, nil)
		wantGet(t, s, afterHash, nil)
		wantUsage(t, s, 2, 200_000)
		check(t, s.Delete(h, a))
		wantGet(t, s, h, nil)
		check(t, s.Delete(h, b))
		wantGet(t, s, h, ErrNotFound)
	})
}

// A bad byte must only cost the chunk that it is in.
func TestDamageDoesNotSpread(t *testing.T) {
	const size = 100_000
	// Where in the entry: content, the hash in the key, the value's length, the
	// flags. The header is 2+1+3+1 bytes and the key 41.
	for name, offset := range map[string]int{"content": 5, "key": -20, "length": -44, "flags": -48} {
		t.Run(name, func(t *testing.T) {
			for _, way := range []string{"open", "reclaim"} {
				t.Run(way, func(t *testing.T) {
					dir := t.TempDir()
					o := testOptions(KindBadger)
					s := open(t, dir, o)
					var chunks [][]byte
					stamps := map[Hash]Stamp{}
					for range 200 { // 20 MB: three files
						data, h := random(size)
						chunks = append(chunks, data)
						stamps[h] = put(t, s, data)
					}
					check(t, s.Close())
					// The first file is garbage collected, the last one is cut off when
					// opening. Two in a row are damaged.
					first := 10
					if way == "open" {
						first = 190
					}
					damage(t, dir, chunks[first], offset)
					damage(t, dir, chunks[first+1], offset)
					s = open(t, dir, o)
					gone := map[int]bool{}
					if way == "reclaim" {
						for i := 20; i < 80; i += 2 {
							h := Sum(chunks[i])
							check(t, s.Delete(h, stamps[h]))
							gone[i] = true
						}
						before, _ := valueLogFiles(s.data.(*badgerData).dir)
						check(t, s.Reclaim(context.Background()))
						if _, err := os.Stat(before[0]); err == nil {
							t.Fatal("the first file wasn't collected")
						}
					}
					for i, c := range chunks {
						switch {
						case gone[i]:
							wantGet(t, s, Sum(c), ErrNotFound)
						case i == first || i == first+1:
							// Not all of these reach the content.
							if _, err := s.Get(Sum(c)); !errors.Is(err, ErrCorrupt) && (err != nil || name == "content" || name == "length") {
								t.Fatalf("damaged chunk %d: %v", i, err)
							}
							put(t, s, c)
							wantGet(t, s, Sum(c), nil)
						default:
							if _, err := s.Get(Sum(c)); err != nil {
								t.Fatalf("chunk %d: %v", i, err)
							}
						}
					}
				})
			}
		})
	}
}

// Reading a bad sector through a memory map is a signal, as is reading past
// the end of a file that got shorter.
func TestUnreadable(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, testOptions(KindBadger))
	var last Hash
	for range 100 {
		data, h := random(100_000)
		put(t, s, data)
		last = h
	}
	first := listFirstVlog(t, s)
	check(t, os.Truncate(first, 1<<20))
	bad := 0
	for _, in := range listAll(t, s, 1000) {
		if _, err := s.Get(in.Hash); errors.Is(err, ErrCorrupt) {
			bad++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if bad < 60 || bad > 75 {
		t.Fatalf("%d are bad", bad)
	}
	wantGet(t, s, last, nil)
	data, _ := random(100_000)
	put(t, s, data)
	if err := s.Reclaim(context.Background()); err == nil {
		t.Fatal("Reclaim should refuse")
	}
	start := time.Now()
	if err := s.Close(); err == nil || time.Since(start) > 10*time.Second {
		t.Fatalf("Close: %v after %v", err, time.Since(start))
	}
}

// snapshot copies the directory of a store in use, as a power failure right
// after a sync would leave it.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	to := t.TempDir()
	check(t, os.CopyFS(to, os.DirFS(dir)))
	return to
}

// After a power failure, recent chunks whose content didn't reach the disk are
// dropped before anyone sees them. Older ones aren't read.
func TestPowerFailure(t *testing.T) {
	for _, kind := range []string{KindBadger, KindFiles} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			o := testOptions(kind)
			s := open(t, dir, o)
			old, oldHash := random(100_000)
			put(t, s, old)
			time.Sleep(20 * time.Millisecond)
			check(t, s.syncAll(stateOpen))
			// As if that was longer ago than the margin.
			at, _, err := s.readState()
			check(t, err)
			at += syncMargin.Milliseconds()
			check(t, s.writeState(at, stateOpen))
			s.last = at + 1
			good, goodHash := random(100_000)
			bad, badHash := random(100_000)
			put(t, s, good)
			st := put(t, s, bad)
			put(t, s, bad)

			crashed := snapshot(t, dir)
			damage(t, crashed, bad, 5000)
			damage(t, crashed, old, 5000)
			c := open(t, crashed, o)
			wantGet(t, c, goodHash, nil)
			wantGet(t, c, badHash, ErrNotFound)
			if ok, err := c.Has(badHash, st); ok || err != nil {
				t.Fatal(ok, err)
			}
			wantGet(t, c, oldHash, ErrCorrupt) // the scrub's work
			wantUsage(t, c, 2, 200_000)
			if n := len(listAll(t, c, 10)); n != 2 {
				t.Fatalf("%d stamps", n)
			}
			put(t, c, bad)
			check(t, c.Close())

			// After closing properly nothing is checked.
			damage(t, crashed, bad, 5000)
			c = open(t, crashed, o)
			wantGet(t, c, badHash, ErrCorrupt)
		})
	}
}

func TestBackgroundSync(t *testing.T) {
	dir := t.TempDir()
	o := testOptions(KindBadger)
	o.syncEvery = 20 * time.Millisecond
	s := open(t, dir, o)
	data, _ := random(1000)
	put(t, s, data)
	l := listAll(t, s, 1)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if at, state, _ := s.readState(); at >= l[0].StoredAt && state == stateOpen {
			break
		}
		if time.Now().After(end) {
			t.Fatal("no sync")
		}
	}
	check(t, s.Close())
	if _, state, _ := s.readState(); state != stateClean {
		t.Fatal(state)
	}
}

// A power failure while Reclaim moves old chunks: where the new copy didn't
// reach the disk the old one is used.
func TestPowerFailureInReclaim(t *testing.T) {
	dir := t.TempDir()
	o := testOptions(KindBadger)
	s := open(t, dir, o)
	var chunks [][]byte
	for i := range 120 {
		data, h := random(100_000)
		st := put(t, s, data)
		if i%2 == 0 {
			chunks = append(chunks, data)
		} else {
			check(t, s.Delete(h, st))
		}
	}
	d := s.data.(*badgerData)
	check(t, d.compact())
	files, _, err := d.garbage()
	check(t, err)
	hashes, err := d.reseal(files[0])
	check(t, err)
	check(t, s.addMoving(files[0], hashes))
	txn := s.db.NewTransaction(false)
	it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte{flushKey}})
	check(t, d.runGC())
	check(t, s.writeState(s.now()+syncMargin.Milliseconds()+1000, stateOpen))
	crashed := snapshot(t, dir)
	it.Close()
	txn.Discard()

	// Damage the newest copy of every chunk that has two.
	all, err := valueLogFiles(filepath.Join(crashed, badgerName))
	check(t, err)
	moved := 0
	for _, c := range chunks {
		var in []string
		for _, f := range all {
			b, err := os.ReadFile(f)
			check(t, err)
			if i := bytes.Index(b, c); i >= 0 {
				in = append(in, f)
				if len(in) == 2 {
					moved++
					b[i+7] ^= 0xff
					check(t, os.WriteFile(f, b, 0o600))
				}
			}
		}
	}
	if moved == 0 {
		t.Fatal("nothing was moved")
	}
	t.Logf("%d were moved", moved)
	c := open(t, crashed, o)
	for _, data := range chunks {
		wantGet(t, c, Sum(data), nil)
	}
	wantUsage(t, c, int64(len(chunks)), uint64(len(chunks))*100_000)
	check(t, c.Reclaim(context.Background()))
	if _, err := os.Stat(filepath.Join(crashed, badgerName, filepath.Base(files[0]))); err == nil {
		t.Fatal("the emptied file is still there")
	}
	for _, data := range chunks {
		wantGet(t, c, Sum(data), nil)
	}
}

func TestFull(t *testing.T) {
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		s := open(t, dir, o)
		data, h := random(1000)
		st := put(t, s, data)
		total, free, err := diskSpace(dir)
		check(t, err)
		if want := min(1<<30, total/50); s.minFree != want {
			t.Fatalf("MinFree is %d, want %d", s.minFree, want)
		}
		if u, err := s.Usage(); err != nil || u.Free > free {
			t.Fatal(u, err)
		}
		check(t, s.Close())
		o.MinFree = total
		s = open(t, dir, o)
		if u, err := s.Usage(); err != nil || u.Free != 0 {
			t.Fatal(u, err)
		}
		more, moreHash := random(1000)
		if _, err := s.Put(moreHash, more); !errors.Is(err, ErrFull) {
			t.Fatal(err)
		}
		wantGet(t, s, h, nil)
		check(t, s.Delete(h, put(t, s, data))) // no new data, so allowed
		check(t, s.Delete(h, st))
		check(t, s.Reclaim(context.Background()))
	})
}

// The largest chunks are far over Badger's limit for a transaction, which
// doesn't count what goes to the value log.
func TestReclaimLarge(t *testing.T) {
	s := open(t, t.TempDir(), testOptions(KindBadger))
	var keep []Hash
	for i := range 20 {
		data, h := random(MaxSize)
		st := put(t, s, data)
		if i%2 == 0 {
			keep = append(keep, h)
		} else {
			check(t, s.Delete(h, st))
		}
	}
	check(t, s.Reclaim(context.Background()))
	for _, h := range keep {
		wantGet(t, s, h, nil)
	}
	if n := onDisk(t, s.dir); n > 10*MaxSize*10/7+3*testVlogSize {
		t.Fatalf("%d MB on disk", n>>20)
	}
}

func listFirstVlog(t *testing.T, s *store) string {
	files, err := valueLogFiles(s.data.(*badgerData).dir)
	check(t, err)
	return files[0]
}

func TestLeftovers(t *testing.T) {
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		s := open(t, dir, o)
		keep, keepHash := random(5000)
		put(t, s, keep)
		// Content without a stamp, as a crash in Put can leave.
		orphan := func() Hash {
			data, h := random(5000)
			txn := s.db.NewTransaction(true)
			defer txn.Discard()
			check(t, s.data.write(txn, h, data))
			check(t, txn.Commit())
			return h
		}
		one := orphan()
		s.leftBehind()
		check(t, s.Reclaim(context.Background()))
		wantGet(t, s, one, ErrNotFound)
		wantGet(t, s, keepHash, nil)

		two := orphan()
		// A stamp without content, as only a power failure can.
		lost, st := Sum([]byte("lost")), newStamp()
		txn := s.db.NewTransaction(true)
		check(t, txn.Set(stampKey(lost, st), encodeInfo(4, 0)))
		check(t, txn.Commit())
		check(t, s.Close())
		if o.Kind == KindFiles {
			check(t, os.WriteFile(filepath.Join(dir, tmpName, "x"), keep, 0o600))
		}
		s = open(t, dir, o)
		wantGet(t, s, two, ErrNotFound)
		if ok, err := s.Has(lost, st); ok || err != nil {
			t.Fatal(ok, err)
		}
		wantUsage(t, s, 1, 5000)
		if e, _ := os.ReadDir(filepath.Join(dir, tmpName)); len(e) > 0 {
			t.Fatal("temporary files were left")
		}
	})
}

// Many goroutines store and delete the same few chunks while others read, list
// and reclaim. Whoever holds a stamp must find the chunk.
func TestConcurrent(t *testing.T) {
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		s := open(t, dir, o)
		var datas [][]byte
		for range 12 {
			data, _ := random(100_000)
			datas = append(datas, data)
		}
		rounds := 300
		if o.Sync {
			rounds = 40
		}
		var wg, bg sync.WaitGroup
		done := make(chan struct{})
		fail := func(err error) {
			if err != nil {
				t.Error(err)
			}
		}
		for range 8 {
			wg.Go(func() {
				for range rounds {
					data := datas[rand.IntN(len(datas))]
					h := Sum(data)
					st, err := s.Put(h, data)
					fail(err)
					_, err = s.Get(h)
					fail(err)
					ok, err := s.Has(h, st)
					if !ok || err != nil {
						t.Error("stamp missing", err)
					}
					fail(s.Delete(h, st))
				}
			})
		}
		bg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					_, err := s.List(Hash{}, 5)
					fail(err)
					_, err = s.Usage()
					fail(err)
					if _, err := s.Get(Sum(datas[0])); err != nil && !errors.Is(err, ErrNotFound) {
						t.Error(err)
					}
				}
			}
		})
		bg.Go(func() {
			for {
				select {
				case <-done:
					return
				case <-time.After(20 * time.Millisecond):
					fail(s.Reclaim(context.Background()))
				}
			}
		})
		wg.Wait()
		close(done)
		bg.Wait()
		wantUsage(t, s, 0, 0)
		if l := listAll(t, s, 100); len(l) > 0 {
			t.Fatalf("%d stamps are left", len(l))
		}
		for _, d := range datas {
			wantGet(t, s, Sum(d), ErrNotFound)
		}
	})
}

// Space comes back, and nothing else changes, over several rounds with others
// writing and reading meanwhile.
func TestReclaim(t *testing.T) {
	for _, kind := range []string{KindBadger, KindFiles} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			o := testOptions(kind)
			s := open(t, dir, o)
			live := map[Hash]Stamp{}
			var mu sync.Mutex
			add := func() {
				data, h := random(200_000)
				st, err := s.Put(h, data)
				if err != nil {
					t.Error(err)
				}
				mu.Lock()
				live[h] = st
				mu.Unlock()
			}
			for round := range 4 {
				for len(live) < 400 { // 80 MB
					add()
				}
				full := onDisk(t, dir)
				n := 0
				for h, st := range live {
					if n++; n > 200 {
						break
					}
					check(t, s.Delete(h, st))
					delete(live, h)
				}
				var wg sync.WaitGroup
				var stop atomic.Bool
				wg.Go(func() {
					for i := 0; i < 20 && !stop.Load(); i++ {
						add()
					}
				})
				check(t, s.Reclaim(context.Background()))
				stop.Store(true)
				wg.Wait()
				after, used := onDisk(t, dir), int64(len(live))*200_000
				t.Logf("round %d: %d MB before, %d MB after, %d MB live", round, full/1e6, after/1e6, used/1e6)
				if kind == KindFiles {
					if after > used+24<<20 { // the index, with its log of 16 MiB
						t.Fatalf("%d bytes on disk", after)
					}
				} else {
					// Leave out the file being written, which Badger makes twice its size.
					files, err := valueLogFiles(s.data.(*badgerData).dir)
					check(t, err)
					var log int64
					for _, f := range files[:len(files)-1] {
						fi, err := os.Stat(f)
						check(t, err)
						log += fi.Size()
					}
					// Up to 30% garbage in each file.
					if limit := used * 10 / 7; log > limit {
						t.Fatalf("the value log has %d bytes, want at most %d", log, limit)
					}
				}
				if round == 2 {
					check(t, s.Close())
					s = open(t, dir, o)
				}
				for h := range live {
					wantGet(t, s, h, nil)
				}
				wantUsage(t, s, int64(len(live)), uint64(used))
			}
			for h, st := range live {
				check(t, s.Delete(h, st))
			}
			check(t, s.Reclaim(context.Background()))
			if n := onDisk(t, dir); n > 5*testVlogSize {
				t.Fatalf("%d bytes on disk with nothing stored", n)
			}
		})
	}
}

func TestReclaimStops(t *testing.T) {
	s := open(t, t.TempDir(), testOptions(KindBadger))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Reclaim(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() { done <- s.Reclaim(context.Background()) }()
	check(t, s.Close())
	if err := <-done; err != nil && !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

// TestKill kills a process that is writing, and looks for everything it said
// it had stored.
func TestKill(t *testing.T) {
	if dir := os.Getenv("CHUNKSTORE_KILL_DIR"); dir != "" {
		killChild(dir, os.Getenv("CHUNKSTORE_KILL_KIND"), os.Getenv("CHUNKSTORE_KILL_SYNC") == "true")
	}
	each(t, func(t *testing.T, o Options) {
		dir := t.TempDir()
		stored, deleted := map[string]bool{}, map[string]bool{}
		for round := range 4 {
			cmd := exec.Command(os.Args[0], "-test.run=^TestKill$")
			cmd.Env = append(os.Environ(), "CHUNKSTORE_KILL_DIR="+dir, "CHUNKSTORE_KILL_KIND="+o.Kind, fmt.Sprintf("CHUNKSTORE_KILL_SYNC=%v", o.Sync))
			cmd.Stderr = os.Stderr
			out, err := cmd.StdoutPipe()
			check(t, err)
			check(t, cmd.Start())
			kill := time.AfterFunc(time.Duration(400+rand.IntN(500))*time.Millisecond, func() { cmd.Process.Kill() })
			n := 0
			for sc := bufio.NewScanner(out); sc.Scan(); {
				op, what, ok := strings.Cut(sc.Text(), " ")
				if !ok || len(what) != 64+1+32 {
					continue // cut off
				}
				switch op {
				case "put":
					n++
					stored[what] = true
				case "deleting": // may or may not have happened
					delete(stored, what)
				case "deleted":
					deleted[what] = true
				default:
					t.Fatal(sc.Text())
				}
			}
			kill.Stop()
			if err := cmd.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
				t.Fatalf("child: %v", err)
			}
			if n == 0 && round > 0 {
				t.Log("nothing was stored this round")
			}

			s := open(t, dir, o)
			there := map[string]bool{}
			for _, in := range listAll(t, s, 1000) {
				there[in.Hash.String()+" "+in.Stamp.String()] = true
				wantGet(t, s, in.Hash, nil) // no stamp without content
			}
			for k := range stored {
				if !there[k] {
					t.Fatalf("round %d: %s was acknowledged and is gone", round, k)
				}
			}
			for k := range deleted {
				if there[k] {
					t.Fatalf("round %d: %s was deleted and is back", round, k)
				}
			}
			if round%2 == 1 {
				check(t, s.Reclaim(context.Background()))
				for k := range stored {
					h, _ := ParseHash(k[:64])
					wantGet(t, s, h, nil)
				}
			}
			t.Logf("round %d: %d stored, %d kept in all, %d deleted", round, n, len(stored), len(deleted))
			check(t, s.Close())
		}
	})
}

func killChild(dir, kind string, sync bool) {
	o := testOptions(kind)
	o.Sync = sync
	s, err := Open(dir, o)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	go func() {
		for {
			s.Reclaim(context.Background())
			time.Sleep(50 * time.Millisecond)
		}
	}()
	for range 4 {
		go func() {
			for {
				data, h := random(20_000 + rand.IntN(200_000))
				st, err := s.Put(h, data)
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(3)
				}
				// One write each, so that lines don't mix.
				io.WriteString(os.Stdout, fmt.Sprintf("put %v %v\n", h, st))
				if rand.IntN(3) == 0 {
					io.WriteString(os.Stdout, fmt.Sprintf("deleting %v %v\n", h, st))
					if s.Delete(h, st) == nil {
						io.WriteString(os.Stdout, fmt.Sprintf("deleted %v %v\n", h, st))
					}
				}
			}
		}()
	}
	select {}
}
