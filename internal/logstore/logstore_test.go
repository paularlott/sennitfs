package logstore

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/room"
)

// options has files so small that there are many.
func options(sync bool) Options {
	o := Options{FileSize: 20000}
	if !sync {
		o.Every = 20 * time.Millisecond
	}
	return o
}

// model is what the log should hold.
type model struct {
	base    mlog.Position
	entries []mlog.Entry
	hard    mlog.HardState
	wit     map[string]mlog.Witness
}

func (m *model) last() mlog.Position {
	if len(m.entries) == 0 {
		return m.base
	}
	e := m.entries[len(m.entries)-1]
	return mlog.Position{Epoch: e.Epoch, Index: e.Index}
}

func same(t *testing.T, s *Store, m *model) {
	t.Helper()
	if s.Last() != m.last() || s.Base() != m.base {
		t.Fatalf("log is %v..%v, should be %v..%v", s.Base(), s.Last(), m.base, m.last())
	}
	var got []mlog.Entry
	for i := m.base.Index + 1; i <= m.last().Index; {
		es, err := s.Read(i, 200)
		if err != nil || len(es) == 0 {
			t.Fatalf("read %d: %v, %d entries", i, err, len(es))
		}
		got = append(got, es...)
		i += uint64(len(es))
	}
	if len(got) != len(m.entries) {
		t.Fatalf("%d entries, not %d", len(got), len(m.entries))
	}
	for i, e := range m.entries {
		if got[i].Index != e.Index || got[i].Epoch != e.Epoch || got[i].Set != e.Set || !bytes.Equal(got[i].Data, e.Data) {
			t.Fatalf("entry %d is %v, not %v", e.Index, got[i], e)
		}
		if ep, ok := s.EpochAt(e.Index); !ok || ep != e.Epoch {
			t.Fatalf("epoch of %d is %d, not %d", e.Index, ep, e.Epoch)
		}
	}
	if ep, ok := s.EpochAt(m.base.Index); !ok || ep != m.base.Epoch {
		t.Fatalf("epoch of the base is %d %v", ep, ok)
	}
	if m.base.Index > 0 {
		if _, ok := s.EpochAt(m.base.Index - 1); ok {
			t.Fatal("epoch known before the base")
		}
	}
	if _, ok := s.EpochAt(m.last().Index + 1); ok {
		t.Fatal("epoch known after the end")
	}
	if h, _, err := s.Load(); err != nil || h != m.hard {
		t.Fatalf("hard state %v %v, not %v", h, err, m.hard)
	}
	for p, w := range m.wit {
		if g, ok := s.Witness(p); !ok || g != w {
			t.Fatalf("witness %s is %v, not %v", p, g, w)
		}
	}
}

func TestAgainstModel(t *testing.T) {
	for seed := range uint64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 1))
			dir := t.TempDir()
			open := func() *Store {
				s, err := Open(dir, options(seed%2 == 0))
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := open()
			if _, exists, _ := s.Load(); exists {
				t.Fatal("a new log exists")
			}
			m := &model{wit: map[string]mlog.Witness{}}
			epoch := uint64(64)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			for step := range 400 {
				switch k := r.IntN(20); {
				case k < 12:
					at := m.last().Index + 1
					if r.IntN(4) == 0 && len(m.entries) > 0 { // replace the end
						at -= uint64(r.IntN(min(len(m.entries), 20)) + 1)
						epoch += 64
					}
					var es []mlog.Entry
					for i := range uint64(r.IntN(8) + 1) {
						e := mlog.Entry{Index: at + i, Epoch: epoch, Set: r.IntN(10) == 0}
						if r.IntN(5) > 0 {
							e.Data = []byte(fmt.Sprintf("%d-%d-%d", step, i, r.IntN(1000)))
						}
						es = append(es, e)
					}
					check(s.Append(es))
					m.entries = append(m.entries[:at-m.base.Index-1:at-m.base.Index-1], es...)
				case k < 14 && len(m.entries) > 0:
					n := r.IntN(len(m.entries)) + 1
					e := m.entries[n-1]
					check(s.Compact(e.Index))
					m.base, m.entries = mlog.Position{Epoch: e.Epoch, Index: e.Index}, m.entries[n:]
				case k == 14:
					epoch += 64
					m.base, m.entries = mlog.Position{Epoch: epoch, Index: m.last().Index + uint64(r.IntN(100))}, nil
					check(s.Reset(m.base))
				case k == 15:
					m.hard = mlog.HardState{Promised: epoch, Recovering: r.IntN(2) == 0, Disk: r.Uint64(), Numbered: r.IntN(2) == 0,
						Number: r.Uint32(), Settled: r.Uint64(), Gone: mlog.Position{Epoch: r.Uint64(), Index: r.Uint64()}, Founding: "list"[:r.IntN(5)]}
					check(s.SaveHard(m.hard))
				case k == 16:
					w := mlog.Witness{Promised: epoch, Last: m.last()}
					m.wit["m2"] = w
					check(s.SaveWitness("m2", w))
				case k == 17:
					check(s.Close())
					s = open()
				}
				if step%10 == 0 {
					same(t, s, m)
				}
			}
			same(t, s, m)
			check(s.Close())
			s = open()
			same(t, s, m)
			s.Close()
		})
	}
}

// A log of 0.1.0 has no more in its hard state than what was promised.
func TestOfOldVersion(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, options(true))
	if err != nil {
		t.Fatal(err)
	}
	f := s.files[0].f
	var head [headSize]byte
	if _, err := f.ReadAt(head[:], 0); err != nil {
		t.Fatal(err)
	}
	f.Truncate(0)
	s.next, s.end = u64(head[8:]), 0
	b := append(put(s.begin('S'), 640), 0, 1)
	b = put(b, 64, 5) // the base
	b = encodeWitness(append(b, 2, 'm', '2'), mlog.Witness{Promised: 576, Last: mlog.Position{Epoch: 64, Index: 7}})
	s.mu.Lock()
	_, err = s.write(b, true)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(dir, options(true)); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h, exists, err := s.Load()
	if w, ok := s.Witness("m2"); err != nil || !exists || h != (mlog.HardState{Promised: 640}) || s.Base().Index != 5 || !ok || w.Last.Index != 7 {
		t.Fatal(h, exists, err, s.Base(), w)
	}
}

// TestKilled kills a process that is writing, many times, and checks that all
// it said it had written is there.
func TestKilled(t *testing.T) {
	if dir := os.Getenv("SENNIT_LOG_WRITER"); dir != "" {
		s, err := Open(dir, options(os.Getenv("SENNIT_SYNC") != ""))
		if err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		for {
			i := s.Last().Index + 1
			if err := s.Append([]mlog.Entry{{Index: i, Epoch: 64, Data: fmt.Appendf(nil, "entry %d", i)}, {Index: i + 1, Epoch: 64, Data: fmt.Appendf(nil, "entry %d", i+1)}}); err != nil {
				os.Exit(1)
			}
			fmt.Println(i + 1)
			if i%100 == 1 && i > 200 {
				if err := s.Compact(i - 150); err != nil {
					os.Exit(1)
				}
			}
		}
	}
	for _, sync := range []string{"", "1"} {
		t.Run("sync"+sync, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "log")
			told := uint64(0)
			for range 10 {
				cmd := exec.Command(os.Args[0], "-test.run=^TestKilled$")
				cmd.Env = append(os.Environ(), "SENNIT_LOG_WRITER="+dir, "SENNIT_SYNC="+sync)
				var out bytes.Buffer
				cmd.Stdout = &out
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Duration(300+rand.IntN(200)) * time.Millisecond)
				cmd.Process.Kill()
				cmd.Wait()
				lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
				if len(lines) > 1 { // the last may be cut short
					fmt.Sscan(string(lines[len(lines)-2]), &told)
				}
				s, err := Open(dir, options(sync != ""))
				if err != nil {
					t.Fatal(err)
				}
				last := s.Last().Index
				if last < told {
					t.Fatalf("said to have %d, has %d", told, last)
				}
				if last%2 != 0 {
					t.Fatalf("half of a pair: %d", last)
				}
				for i := s.Base().Index + 1; i <= last; {
					es, err := s.Read(i, 1<<20)
					if err != nil || len(es) == 0 {
						t.Fatal(err)
					}
					for _, e := range es {
						if string(e.Data) != fmt.Sprintf("entry %d", e.Index) {
							t.Fatalf("entry %d is %q", e.Index, e.Data)
						}
					}
					i += uint64(len(es))
				}
				s.Close()
			}
			if told == 0 {
				t.Fatal("nothing was written")
			}
			t.Logf("%d entries", told)
		})
	}
}

func TestFull(t *testing.T) {
	s, err := Open(t.TempDir(), Options{MinFree: 1 << 62})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Room() != mlog.None {
		t.Fatal("a full disk has room")
	}
	s.bad = func() error { return syscall.ENOSPC }
	if err := s.Append([]mlog.Entry{{Index: 1, Epoch: 1}}); !errors.Is(err, mlog.ErrNoRoom) {
		t.Fatal("wrote to a full disk:", err)
	}
	if !reflect.DeepEqual(s.Last(), mlog.Position{}) {
		t.Fatal("kept what it refused")
	}
}

// What found no room can be written later, and what was there before stays, also
// when half a frame was written, and when a new file was to be begun.
func TestFullForAWhile(t *testing.T) {
	dir := t.TempDir()
	o := Options{MinFree: 1, FileSize: 4096}
	s, err := Open(dir, o)
	if err != nil {
		t.Fatal(err)
	}
	var at uint64
	add := func(s *Store) error {
		err := s.Append([]mlog.Entry{{Index: at + 1, Epoch: 1, Data: bytes.Repeat([]byte{byte(at)}, 500)}})
		if err == nil {
			at++
		}
		return err
	}
	same := func(s *Store) {
		t.Helper()
		if s.Last().Index != at {
			t.Fatalf("ends at %v, not %d", s.Last(), at)
		}
		for i := uint64(1); i <= at; i++ {
			l, err := s.Read(i, 1)
			if err != nil || len(l) == 0 || !bytes.Equal(l[0].Data, bytes.Repeat([]byte{byte(i - 1)}, 500)) {
				t.Fatal(i, l, err)
			}
		}
	}
	good := s.bad
	files := 0
	for range 60 { // over several files
		if err := add(s); err != nil {
			t.Fatal(err)
		}
		s.bad = func() error {
			s.files[len(s.files)-1].f.WriteAt([]byte("some of it"), s.end)
			return syscall.ENOSPC
		}
		if err := add(s); !errors.Is(err, mlog.ErrNoRoom) {
			t.Fatal(err)
		}
		s.bad = good
		files = max(files, len(s.files))
	}
	same(s)
	if files < 5 {
		t.Fatal(files, "files")
	}
	s.bad = func() error { return syscall.ENOSPC }
	add(s)
	s.Close()
	if s, err = Open(dir, o); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	same(s)
	if err := add(s); err != nil {
		t.Fatal(err)
	}
	same(s)
}

// Little and none are told apart, and the reserve is let go of only when needed.
func TestRoom(t *testing.T) {
	dir := t.TempDir()
	free, err := room.Free(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := room.NewReserve(dir, "reserve", 1<<20)
	for _, x := range []struct {
		least uint64
		want  mlog.Room
	}{{1, mlog.Enough}, {free * 3 / 4, mlog.Little}, {free * 2, mlog.None}} {
		s, err := Open(filepath.Join(dir, fmt.Sprint(x.least)), Options{MinFree: x.least, Reserve: r})
		if err != nil {
			t.Fatal(err)
		}
		if s.Room() != x.want {
			t.Errorf("with %d least: %v", x.least, s.Room())
		}
		if !r.There() {
			t.Fatal("no reserve")
		}
		n := 0
		s.bad = func() error {
			if n++; n == 1 {
				return syscall.ENOSPC
			}
			return nil
		}
		if err := s.Append([]mlog.Entry{{Index: 1, Epoch: 1}}); err != nil || r.There() {
			t.Fatal(err, r.There())
		}
		s.Close()
		if err := r.Restore(0); err != nil {
			t.Fatal(err)
		}
	}
}

func some(first uint64, n int, epoch uint64) (l []mlog.Entry) {
	for i := range uint64(n) {
		l = append(l, mlog.Entry{Index: first + i, Epoch: epoch, Data: make([]byte, 100)})
	}
	return l
}

// A disk that hangs has nobody wait for long, and what was given up doesn't count.
func TestStuck(t *testing.T) {
	for _, every := range []time.Duration{0, 10 * time.Millisecond} {
		dir := t.TempDir()
		s, err := Open(dir, Options{Every: every, Slow: 50 * time.Millisecond, FileSize: 4096})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Append(some(1, 5, 1)); err != nil {
			t.Fatal(err)
		}
		hang := make(chan struct{})
		var hangs atomic.Bool
		s.mu.Lock()
		s.bad = func() error {
			if hangs.Load() {
				<-hang
			}
			return nil
		}
		s.mu.Unlock()
		hangs.Store(true)
		began := time.Now()
		if err := s.Append(some(6, 3, 1)); !errors.Is(err, mlog.ErrStuck) {
			t.Fatal(err)
		}
		if err := s.SaveHard(mlog.HardState{Promised: 9}); !errors.Is(err, mlog.ErrStuck) {
			t.Fatal(err)
		}
		if l, _ := s.Read(1, 1<<20); len(l) != 5 || s.Last().Index != 5 {
			t.Error("what was given up is there:", len(l), s.Last())
		}
		if d := time.Since(began); d > time.Second {
			t.Error("it took", d)
		}
		hangs.Store(false)
		close(hang)
		for began := time.Now(); ; time.Sleep(time.Millisecond) {
			if err := s.Append(some(6, 200, 2)); err == nil {
				break
			} else if !errors.Is(err, mlog.ErrStuck) || time.Since(began) > 5*time.Second {
				t.Fatal(err)
			}
		}
		s.flushing.Store(time.Now().Add(-time.Minute).UnixNano())
		if err := s.Append(some(206, 1, 2)); !errors.Is(err, mlog.ErrStuck) {
			t.Error("while a flush hangs:", err)
		}
		s.flushing.Store(0)
		if err := s.Append(some(206, 1, 2)); err != nil { // in another file
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if s, err = Open(dir, Options{Every: every}); err != nil {
			t.Fatal(err)
		}
		if e, _ := s.EpochAt(6); e != 2 || s.Last().Index != 206 {
			t.Error("after opening it again:", e, s.Last())
		}
		s.Close()
	}
}
