package nfs

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

func (m *machine) punch(ino, off, end uint64) error {
	return m.again(func() error {
		epoch := m.s.currentEpoch()
		i, err := m.c.Inode(m.ctx, ino)
		if err != nil {
			return err
		}
		size := m.s.attr(i, true).Size
		return m.s.punch(m.ctx, ino, off, min(end, size), size, epoch)
	})
}

// stored is which pieces of the file the cluster has something of.
func (x *journalTest) stored() (l []uint64) {
	c := x.c.Client("looks")
	defer c.Close()
	for idx := range uint64(16) {
		none, err := c.Empty(x.Context(), x.ino, idx*4096, 4096)
		x.ok(err)
		if !none {
			l = append(l, idx)
		}
	}
	return l
}

// Holes, writes synced or not, and cuts, against a model. The machine dies again
// and again after a sync, with some of it only in the file's journal.
func TestHolesModel(t *testing.T) {
	for range 4 {
		seed := rand.Uint64()
		t.Run("", func(t *testing.T) {
			x := newJournalTest(t, 3, 2)
			r := rand.New(rand.NewPCG(seed, 1))
			t.Log("seed", seed)
			const size = 16 * 4096
			want := make([]byte, size)
			for i := range want {
				want[i] = byte(1 + r.IntN(255))
			}
			a, b := x.machine("a"), x.machine("b")
			x.ok(a.write(x.ino, 0, want))
			journals := 0
			for round := range 12 {
				for range 60 {
					off := r.IntN(size)
					switch r.IntN(8) {
					case 0, 1: // of any size and place
						end := min(size, off+1+r.IntN(5*4096))
						x.ok(a.punch(x.ino, uint64(off), uint64(end)))
						clear(want[off:end])
					case 2: // whole pieces
						off, end := off/4096*4096, min(size, (off/4096+1+r.IntN(3))*4096)
						x.ok(a.punch(x.ino, uint64(off), uint64(end)))
						clear(want[off:end])
					case 3:
						x.has(a, want)
					default:
						p := make([]byte, 1+r.IntN(min(700, size-off)))
						for i := range p {
							p[i] = byte(1 + r.IntN(255))
						}
						x.ok(a.write(x.ino, uint64(off), p))
						copy(want[off:], p)
						if r.IntN(3) > 0 {
							x.ok(a.sync(x.ino))
						}
					}
				}
				x.ok(a.sync(x.ino))
				if a.hasJournal(x.ino) {
					journals++
				}
				if round%2 == 1 {
					a.kill()
					a = x.machine("a")
				}
				x.has(b, want)
				x.has(a, want)
			}
			if journals == 0 {
				t.Error("it never had a journal")
			}
		})
	}
}

// Room is given back, also in the last piece, which isn't whole.
func TestHolesRoom(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a := x.machine("a")
	b := make([]byte, 10*4096+100)
	for i := range b {
		b[i] = 1
	}
	x.ok(a.write(x.ino, 0, b))
	x.ok(a.sync(x.ino))
	x.ok(a.punch(x.ino, 4000, 3*4096+1)) // pieces 1 and 2
	x.ok(a.punch(x.ino, 9*4096, uint64(len(b))))
	x.ok(a.sync(x.ino))
	clear(b[4000 : 3*4096+1])
	clear(b[9*4096:])
	x.has(a, b)
	x.has(x.machine("b"), b)
	if l := x.stored(); len(l) != 7 || l[1] != 3 || l[6] != 8 {
		t.Errorf("stored are pieces %v", l)
	}
}

// What was asked for under a lock isn't done once that is lost.
func TestHolesLockLost(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a, b := x.machine("a"), x.machine("b")
	want := x.steps(a)
	epoch := a.s.currentEpoch()
	a.s.lost(a.l.reset())
	if err := a.s.punch(a.ctx, x.ino, 0, uint64(len(want)), uint64(len(want)), epoch); err == nil {
		t.Error("it was done")
	}
	x.has(b, want)
}

// A snapshot keeps what was there.
func TestHolesSnapshot(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a := x.machine("a")
	want := x.steps(a)
	if _, err := a.c.TakeSnapshot(a.ctx, &meta.TakeSnapshot{Bucket: "files", Name: "s"}); err != nil {
		t.Fatal(err)
	}
	x.ok(a.punch(x.ino, 0, uint64(len(want))))
	x.has(a, make([]byte, len(want)))
	i, err := a.c.Path(a.ctx, "files", ".snapshots/s/db")
	x.ok(err)
	got, err := a.read(i.Ino, 0, len(want))
	x.ok(err)
	if !bytes.Equal(got, want) {
		t.Errorf("the snapshot has %q", short(got))
	}
}
