package nfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/clienttest"
	"github.com/paularlott/sennitfs/internal/meta"
)

// machine is what a mount is made of, but for the kernel.
type machine struct {
	name   string
	c      *client.Client
	s      *store
	b      *backend
	l      *locks
	ctx    context.Context
	cancel context.CancelFunc
	cut    atomic.Bool   // it has no master, but the chunk servers
	lost   atomic.Uint64 // how often its locks were
}

type cutCluster struct {
	*clienttest.Cluster
	cut *atomic.Bool
}

var errCut = errors.New("cut off")

func (c cutCluster) Command(ctx context.Context, x *meta.Command) (*meta.Reply, error) {
	if c.cut.Load() {
		return nil, errCut
	}
	r, err := c.Cluster.Command(ctx, x)
	if c.cut.Load() {
		return nil, errCut
	}
	return r, err
}

func (c cutCluster) Query(ctx context.Context, x *meta.Query) (*meta.Answer, error) {
	if c.cut.Load() {
		return nil, errCut
	}
	return c.Cluster.Query(ctx, x)
}

func (c cutCluster) Watch(ctx context.Context, x *meta.Watch) (*meta.Watched, error) {
	if c.cut.Load() {
		return nil, errCut
	}
	return c.Cluster.Watch(ctx, x)
}

func init() { journalWait, journalHold = 50*time.Millisecond, time.Second } // so that there are many

func newMachine(c *clienttest.Cluster, name string, log *slog.Logger) *machine {
	m := &machine{name: name}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	var p atomic.Pointer[machine]
	with := func(fn func(*machine)) {
		if m := p.Load(); m != nil {
			fn(m)
		}
	}
	m.c = client.New(client.Config{Cluster: cutCluster{c, &m.cut}, Gateway: name, Kind: "mount", Logger: log, Patience: 3 * time.Second,
		Remember: 64 << 20, RememberMin: 1 << 20, CacheBytes: 1 << 20, KeepLocks: 2 * time.Second,
		OnForgot: func() { with(func(m *machine) { m.s.Doubt() }) },
		OnSealed: func(ino, at uint64) { with(func(m *machine) { m.s.Sealed(ino, at) }) },
		OnSessionLost: func() {
			with(func(m *machine) { m.lost.Add(1); m.s.lost(m.l.reset()) })
		},
		Settle:     func(ctx context.Context, ino uint64) error { return m.s.saveDraft(ctx, ino) },
		BeforeGive: func(_ context.Context, ino uint64) error { return m.s.safe(ino) }})
	m.l = newLocks(m.ctx, m.c, log)
	m.s = newStore(m.ctx, m.c, log, 64<<20, m.l.held)
	m.s.journals = true
	m.l.flush = m.s.safe
	m.b = &backend{c: m.c, log: log, data: m.s, mount: true}
	p.Store(m)
	go m.s.run(m.ctx)
	return m
}

// kill is as if the machine was switched off.
func (m *machine) kill() {
	m.cut.Store(true)
	m.cancel()
	m.c.Close()
}

func (m *machine) again(fn func() error) error {
	for end := time.Now().Add(10 * time.Second); ; {
		err := fn()
		if err == nil || codeOf(err) != gonfs.NFSStatusJukebox || m.ctx.Err() != nil || time.Now().After(end) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (m *machine) write(ino, off uint64, b []byte) error {
	return m.writeAs(m.lost.Load(), ino, off, b)
}

// writeAs is for who has locks since they were lost gen times.
func (m *machine) writeAs(gen, ino, off uint64, b []byte) error {
	return m.again(func() error {
		epoch := m.s.currentEpoch() // before it is looked at, as in Mount.Write
		if m.lost.Load() != gen {
			return errors.New("the locks were lost")
		}
		_, _, err := m.s.write(m.ctx, &gonfs.WriteRequest{Cred: &gonfs.Cred{Known: true}, Ino: ino, Off: off, Data: bytes.Clone(b), Epoch: epoch})
		return err
	})
}

// sync is fsync.
func (m *machine) sync(ino uint64) error {
	f := m.s.use(ino)
	defer m.s.unuse(f)
	if m.s.journal(m.ctx, f) {
		return nil
	}
	err := m.again(func() error { return m.s.save(m.ctx, f) })
	m.s.lock()
	defer m.s.mu.Unlock()
	if f.lost {
		f.lost = false
		return errors.New("some of it was lost")
	}
	return err
}

func (m *machine) read(ino uint64, off uint64, n int) ([]byte, error) {
	b := make([]byte, n)
	for at := 0; at < n; {
		var k int
		var end bool
		if err := m.again(func() (err error) {
			if err = m.s.sure(ino); err == nil {
				k, end, _, err = m.b.Read(m.ctx, &gonfs.Cred{Known: true}, ino, b[at:], off+uint64(at))
			}
			return err
		}); err != nil {
			return nil, err
		}
		if at += k; end || k == 0 {
			return b[:at], nil
		}
	}
	return b, nil
}

func (m *machine) hasJournal(ino uint64) bool {
	m.s.lock()
	defer m.s.mu.Unlock()
	f := m.s.files[ino]
	return f != nil && f.jn.j != nil
}

func testLog(t *testing.T) *slog.Logger {
	if os.Getenv("LOG") == "" {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type journalTest struct {
	*testing.T
	c      *clienttest.Cluster
	log    *slog.Logger
	ino    uint64       // of a file
	ending sync.RWMutex // held to end a session
}

// hasSession says whether a machine's session is the one that the masters know.
func (x *journalTest) hasSession(m *machine) (ok bool) {
	x.c.State.View(func(v *meta.View) error {
		for _, s := range v.Sessions() {
			ok = ok || s.Gateway == m.name
		}
		return nil
	})
	return ok
}

func newJournalTest(t *testing.T, servers, copies int) *journalTest {
	t.Parallel()
	c, err := clienttest.New(t.TempDir(), servers, 4096)
	if err != nil {
		t.Fatal(err)
	}
	x := &journalTest{T: t, c: c, log: testLog(t)}
	c.Log = x.log
	cl := c.Client("setup")
	defer cl.Close()
	ctx := context.Background()
	b, err := cl.CreateBucket(ctx, &meta.CreateBucket{Name: "files", Copies: copies, DirMode: 0777})
	if err != nil {
		t.Fatal(err)
	}
	i, err := cl.Make(ctx, &meta.Make{Parent: b.Root, Name: "db", Kind: meta.File, Mode: 0666})
	if err != nil {
		t.Fatal(err)
	}
	x.ino = i.Ino
	t.Cleanup(func() {
		for _, p := range c.Check() {
			t.Error(p)
		}
		c.Close()
	})
	return x
}

func (x *journalTest) machine(name string) *machine {
	m := newMachine(x.c, name, x.log.With("machine", name))
	x.Cleanup(m.kill)
	return m
}

func (x *journalTest) ok(err error) {
	x.Helper()
	if err != nil {
		x.Fatal(err)
	}
}

// steps writes until the file has a journal and something is in it only.
func (x *journalTest) steps(m *machine) (want []byte) {
	x.Helper()
	for n := range 20 {
		b := []byte(fmt.Sprintf("%08d", n))
		x.ok(m.write(x.ino, uint64(n%5)*3000, b))
		x.ok(m.sync(x.ino))
		want = grown(want, uint64(n%5)*3000, b)
	}
	if !m.hasJournal(x.ino) {
		x.Fatal("the file has no journal")
	}
	return want
}

func grown(b []byte, off uint64, p []byte) []byte {
	if n := int(off) + len(p); n > len(b) {
		b = append(b, make([]byte, n-len(b))...)
	}
	copy(b[off:], p)
	return b
}

func (x *journalTest) has(m *machine, want []byte) {
	x.Helper()
	got, err := m.read(x.ino, 0, len(want)+100)
	x.ok(err)
	if !bytes.Equal(got, want) {
		x.Fatalf("%s reads %d bytes %q, not %d %q", m.name, len(got), short(got), len(want), short(want))
	}
}

func short(b []byte) string {
	var l []string
	for n, p := range bytes.Split(b, []byte{0}) {
		if len(p) > 0 {
			l = append(l, fmt.Sprintf("%d:%.40s", n, p))
		}
	}
	return strings.Join(l, " ")
}

// unlike says where a is another than b.
func unlike(a, b []byte) string {
	var l []string
	for n := 0; n < max(len(a), len(b)); n++ {
		if n < len(a) && n < len(b) && a[n] == b[n] {
			continue
		}
		end := n
		for same := 0; end < max(len(a), len(b)) && same < 8; end++ {
			if same++; end >= len(a) || end >= len(b) || a[end] != b[end] {
				same = 0
			}
		}
		part := func(x []byte) []byte { return x[min(n, len(x)):min(end, len(x), n+100)] }
		l = append(l, fmt.Sprintf("%d to %d is %q and not %q", n, end, part(a), part(b)))
		n = end
	}
	return strings.Join(l, "; ")
}

func (x *journalTest) journals() (l []*meta.Journal) {
	x.c.State.View(func(v *meta.View) error { l = v.Journals(); return nil })
	return l
}

// Another machine sees all that was made safe, at once.
func TestJournalSeen(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a, b := x.machine("a"), x.machine("b")
	want := x.steps(a)
	x.has(b, want)
	x.ok(b.write(x.ino, 0, []byte("from b")))
	x.ok(b.sync(x.ino))
	want = grown(want, 0, []byte("from b"))
	x.has(a, want) // which had written there too
	x.ok(a.s.flushAll())
	x.has(b, want)
}

// So it does when the one that wrote is gone.
func TestJournalAfterCrash(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a, b := x.machine("a"), x.machine("b")
	want := x.steps(a)
	a.kill()
	x.has(b, want)
	if l := x.journals(); len(l) > 0 {
		t.Fatalf("%+v", l[0])
	}
}

// And with one of the two chunk servers, whichever it is.
func TestJournalOnOne(t *testing.T) {
	for n := range 2 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			x := newJournalTest(t, 3, 2)
			a, b := x.machine("a"), x.machine("b")
			want := x.steps(a)
			a.kill()
			x.c.Stop(x.journals()[0].Servers[n])
			x.has(b, want)
		})
	}
}

// With neither it is waited for, and nothing older is shown.
func TestJournalOnNone(t *testing.T) {
	x := newJournalTest(t, 2, 2)
	a, b := x.machine("a"), x.machine("b")
	want := x.steps(a)
	a.kill()
	x.c.Stop("s1")
	x.c.Stop("s2")
	done := make(chan struct{})
	go func() {
		defer close(done)
		got := make([]byte, len(want))
		n, _, err := b.c.ReadAt(context.Background(), x.ino, got, 0)
		if err == nil || errors.Is(err, io.EOF) {
			t.Errorf("read %d bytes: %v", n, err)
		}
	}()
	<-done
	time.Sleep(3 * time.Second)
	x.c.Keeper().TakeIn(context.Background(), x.ino)
	if l := x.c.Keeper().Stuck(); len(l) != 1 || l[0].Ino != x.ino || l[0].Path != "files/db" || len(l[0].Servers) != 2 {
		t.Errorf("stuck: %+v", l)
	}
	x.ok(x.c.Start("s2"))
	x.has(b, want)
}

// When both machines went down since, neither surely has all. The longer one counts.
func TestJournalLongest(t *testing.T) {
	for n := range 2 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			x := newJournalTest(t, 2, 2)
			a, b := x.machine("a"), x.machine("b")
			want := x.steps(a)
			a.kill()
			for k, s := range x.journals()[0].Servers {
				x.c.Stop(s)
				l, err := filepath.Glob(filepath.Join(x.c.Journals(s), "*", "*"))
				if err != nil || len(l) != 2 {
					t.Fatal(l, err)
				}
				for _, f := range l {
					b, err := os.ReadFile(f)
					x.ok(err)
					if filepath.Base(f) == "boot" {
						b = []byte("another")
					} else if k == n {
						b = b[:len(b)/2]
					}
					x.ok(os.WriteFile(f, b, 0600))
				}
				x.ok(x.c.Start(s))
			}
			x.has(b, want)
		})
	}
}

// Whoever holds the folder may remove a file in it that has a journal. The master
// takes that in first, and mustn't want the folder back for it: that waits for the
// removal.
func TestJournalInHeld(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a, b := x.machine("a"), x.machine("b")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	i, err := a.c.Inode(ctx, x.ino)
	x.ok(err)
	for n := 0; ctx.Err() == nil; n++ { // once many are made in a folder it is held
		name := fmt.Sprint("other", n)
		_, err := a.c.Make(ctx, &meta.Make{Parent: i.Parent, Name: name, Kind: meta.File, Mode: 0644})
		x.ok(err)
		time.Sleep(20 * time.Millisecond)
		if _, err := a.c.Lookup(ctx, i.Parent, name); err == nil && a.c.RemoveSoon(ctx, i.Parent, name, false) {
			break
		}
	}
	x.steps(a)
	_, err = a.c.Lookup(ctx, i.Parent, i.Name)
	x.ok(err)
	if len(x.journals()) == 0 || !a.c.RemoveSoon(ctx, i.Parent, i.Name, false) {
		t.Fatal("this tests nothing")
	}
	x.ok(a.c.SettleGone(ctx, i.Parent, i.Name))
	if _, err := b.c.Lookup(ctx, i.Parent, i.Name); meta.CodeOf(err) != meta.NoEntry {
		t.Fatal(err)
	}
}

// holdSaves has saves wait at the masters' door, all but the first ones. held is
// closed once one does. letGo has those that wait fail, and all after them go
// through. It is to be called before there are machines.
func (x *journalTest) holdSaves() (begin func(but int64), held chan struct{}, letGo func()) {
	var on atomic.Bool
	var but atomic.Int64
	held, over := make(chan struct{}), make(chan struct{})
	var once sync.Once
	x.c.Fail = func(what string) error {
		if what != "command:patch" || !on.Load() || but.Add(-1) >= 0 {
			return nil
		}
		once.Do(func() { close(held) })
		<-over
		return errors.New("held up by the test")
	}
	return func(n int64) { but.Store(n); on.Store(true) }, held, func() { on.Store(false); close(over) }
}

// What is just being saved isn't safe yet: a step has that in the journal, too.
func TestJournalWhileSaving(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	begin, held, letGo := x.holdSaves()
	a, b := x.machine("a"), x.machine("b")
	want := x.steps(a)
	begin(0)
	x.ok(a.write(x.ino, 100, []byte("not synced")))
	go a.s.commit(a.ctx, x.ino)
	<-held
	x.ok(a.write(x.ino, 200, []byte("synced")))
	f := a.s.use(x.ino)
	if !a.s.journal(a.ctx, f) {
		t.Fatal("the step isn't in the journal")
	}
	a.s.unuse(f)
	a.kill()
	letGo()
	x.has(b, grown(grown(want, 100, []byte("not synced")), 200, []byte("synced")))
}

// A step is safe once all chunk servers of the journal have it.
func TestJournalNeedsAll(t *testing.T) {
	for n := range 2 {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			x := newJournalTest(t, 3, 2)
			a := x.machine("a")
			want := x.steps(a)
			x.c.Stop(x.journals()[0].Servers[n])
			x.ok(a.write(x.ino, 100, []byte("late")))
			f := a.s.use(x.ino)
			if a.s.journal(a.ctx, f) {
				t.Error("one of them hasn't got it")
			}
			a.s.unuse(f)
			x.ok(a.sync(x.ino))
			x.has(a, grown(want, 100, []byte("late")))
		})
	}
}

// A large save is several changes. Only the last can say that all is there.
func TestJournalLargeSave(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	begin, held, letGo := x.holdSaves()
	a, b := x.machine("a"), x.machine("b")
	want := x.steps(a)
	begin(1)                     // already here: on a busy machine a save begins by itself meanwhile
	for n := range uint64(100) { // each in a piece of its own
		w := []byte(fmt.Sprintf("large %d", n))
		x.ok(a.write(x.ino, n*4096+500, w))
		want = grown(want, n*4096+500, w)
		if n%10 == 9 {
			f := a.s.use(x.ino)
			if !a.s.journal(a.ctx, f) {
				t.Fatal("the step isn't in the journal")
			}
			a.s.unuse(f)
		}
	}
	go a.s.commit(a.ctx, x.ino)
	<-held
	a.kill()
	letGo()
	x.has(b, want)
}

// A save that began before there was a journal mustn't come after what is in one.
func TestJournalAfterSave(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	begin, held, letGo := x.holdSaves()
	a := x.machine("a")
	begin(0)
	x.ok(a.write(x.ino, 0, []byte("first")))
	go a.s.commit(a.ctx, x.ino)
	<-held
	f := a.s.use(x.ino)
	for range journalAfter + 2 {
		x.ok(a.write(x.ino, 0, []byte("later")))
		if a.s.journal(a.ctx, f) {
			t.Error("the file got a journal while it was saved without")
		}
	}
	a.s.unuse(f)
	letGo()
	x.ok(a.sync(x.ino))
	x.has(a, []byte("later"))
}

// Without them the file can be used as it was saved, if somebody says so.
func TestJournalGivenUp(t *testing.T) {
	x := newJournalTest(t, 2, 2)
	a, b := x.machine("a"), x.machine("b")
	x.steps(a)
	k, ctx := x.c.Keeper(), context.Background()
	if k.GiveUp(ctx, x.ino) == nil {
		t.Error("a journal that is in use was given up")
	}
	a.kill()
	x.c.Stop("s1")
	x.c.Stop("s2")
	if k.TakeIn(ctx, x.ino) == nil {
		t.Fatal("a journal was taken in from nowhere")
	}
	x.ok(k.GiveUp(ctx, x.ino))
	_, err := b.read(x.ino, 0, 100)
	x.ok(err)
}

// Who was cut off finds out before it uses what it has.
func TestJournalCutOff(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a, b := x.machine("a"), x.machine("b")
	want := x.steps(a)
	x.ok(a.write(x.ino, 100, []byte("late")))
	a.cut.Store(true)
	x.ok(b.write(x.ino, 3000, []byte("from b")))
	x.ok(b.sync(x.ino))
	want = grown(want, 3000, []byte("from b"))
	x.has(b, want)
	// It can still reach the chunk servers.
	f := a.s.use(x.ino)
	if a.s.journal(a.ctx, f) {
		t.Error("a step without a lease is called safe")
	}
	a.s.unuse(f)
	a.cut.Store(false)
	x.ok(a.sync(x.ino))
	want = grown(want, 100, []byte("late"))
	x.has(a, want)
	x.has(b, want)
}

// Changes of the file itself come after what is in its journal.
func TestJournalAndOthers(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a := x.machine("a")
	cl := x.c.Client("other")
	defer cl.Close()
	ctx := context.Background()
	for what, fn := range map[string]func(want []byte) []byte{
		"cut by itself": func(want []byte) []byte {
			i, err := a.b.inode(ctx, x.ino)
			x.ok(err)
			_, err = a.b.truncate(ctx, a.s.attr(i, true), 5000, nil)
			x.ok(err)
			return want[:5000]
		},
		"cut by another": func(want []byte) []byte {
			_, err := cl.Truncate(ctx, x.ino, 4000, 0)
			x.ok(err)
			return want[:4000]
		},
		"its mode": func(want []byte) []byte {
			m := uint32(0640)
			_, err := cl.SetAttr(ctx, &meta.SetAttr{Ino: x.ino, Attrs: meta.Attrs{Mode: &m}})
			x.ok(err)
			return want
		},
	} {
		time.Sleep(journalWait + 100*time.Millisecond) // it was taken away before
		x.ok(func() error { _, err := cl.Truncate(ctx, x.ino, 0, 0); return err }())
		want := fn(x.steps(a))
		if len(x.journals()) > 0 {
			t.Errorf("%s: there still is a journal", what)
		}
		x.has(a, want)
		got := make([]byte, len(want)+10)
		n, _, err := cl.ReadAt(ctx, x.ino, got, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if !bytes.Equal(got[:n], want) {
			t.Errorf("%s: %q, not %q", what, short(got[:n]), short(want))
		}
	}
}

// One that isn't used is given up.
func TestJournalIdle(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a := x.machine("a")
	x.steps(a)
	for end := time.Now().Add(journalIdle + 10*time.Second); len(x.journals()) > 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the journal is still there")
		}
	}
}

// ---- everything at once

// contents is what a file has to have: must, and then the first of maybe, up to
// some place.
type contents struct {
	sync.Mutex
	must  []byte
	maybe []func([]byte) []byte
	in    int    // how many of them were in it the last time
	turn  uint64 // who has the lock is another
	safe  uint64 // the number of the last step that was made safe
	next  uint64
}

const fileMost = 20000

func (c *contents) settle(got []byte) error {
	b := bytes.Clone(c.must)
	for k := 0; ; k++ {
		if bytes.Equal(b, got) {
			c.must, c.maybe, c.in = b, nil, k
			return nil
		}
		if k == len(c.maybe) {
			return fmt.Errorf("%d bytes %s\nare neither the %d bytes %s\nnor any of %d steps after it. Different: %s", len(got), short(got), len(c.must), short(c.must), k, unlike(got, c.must))
		}
		b = c.maybe[k](b)
	}
}

// modelSteps is how many steps are to be made safe, half of them in a journal.
const modelSteps = 200

func TestJournalModel(t *testing.T) {
	for n := range 6 {
		t.Run(fmt.Sprint(n), func(t *testing.T) { journalModel(t, n) })
	}
}

func journalModel(t *testing.T, n int) {
	x := newJournalTest(t, 3, 2)
	var noise atomic.Bool
	noise.Store(true)
	x.c.Fail = func(what string) error {
		if !noise.Load() || rand.IntN(150) > 0 || what == "watch" {
			return nil
		}
		return errors.New("bad luck at " + what)
	}
	file := &contents{}
	ctx, stop := context.WithTimeout(context.Background(), 75*time.Second)
	defer stop()
	var failed atomic.Bool
	bad := func(f string, a ...any) {
		if !failed.Swap(true) {
			t.Errorf(f, a...)
		}
		stop()
	}
	var steps, taken, kills, inJournal atomic.Int64

	// work is one turn with the lock.
	work := func(m *machine) {
		gen := m.lost.Load()
		o, all := gonfs.LockOwner{Client: m.name, Owner: "p"}, gonfs.LockRange{End: 1 << 62, Exclusive: true}
		for {
			if ctx.Err() != nil || m.ctx.Err() != nil {
				return
			}
			c, err := m.l.Lock(o, name(x.ino), all)
			if err == nil && c == nil {
				break
			}
			if m.lost.Load() != gen {
				return
			}
			time.Sleep(time.Duration(1+rand.IntN(20)) * time.Millisecond)
		}
		got, err := m.read(x.ino, 0, fileMost+100)
		if m.lost.Load() != gen {
			return
		}
		if err != nil {
			return
		}
		// One whose session ended may not know yet, and believe that it has the lock.
		// What it reads is of no use to it, and what it writes is dropped.
		x.ending.RLock()
		if m.lost.Load() != gen || !x.hasSession(m) {
			x.ending.RUnlock()
			return
		}
		file.Lock()
		x.ending.RUnlock()
		was := file.maybe
		if err := file.settle(got); err != nil {
			x.log.Error("THE LOSS", "machine", m.name, "safe", file.safe, "next", file.next)
			bad("%s, with the lock: %v", m.name, err)
		}
		if len(was) > 0 {
			x.log.Info("settled", "machine", m.name, "steps that could be in it", len(was), "are", file.in, "the last", file.next)
		}
		file.turn++
		turn := file.turn
		file.Unlock()
		x.log.Info("turn", "machine", m.name, "turn", turn, "bytes", len(got), "gen", gen)
		for range 1 + rand.IntN(60) {
			if m.lost.Load() != gen || ctx.Err() != nil || m.ctx.Err() != nil {
				return
			}
			file.Lock()
			if file.turn != turn {
				file.Unlock()
				return // the lock went to another, as this one will find out
			}
			var todo []func() error
			note := func(do func() error, does func([]byte) []byte) {
				todo = append(todo, do)
				file.maybe = append(file.maybe, does)
			}
			file.next++
			num := file.next
			if rand.IntN(40) == 0 {
				size := 8 + rand.Uint64N(fileMost-8)
				note(func() error {
					// Who cuts a file isn't stopped by a session that ended just now.
					x.ending.RLock()
					defer x.ending.RUnlock()
					if m.lost.Load() != gen || !x.hasSession(m) {
						return errors.New("the locks were lost")
					}
					return m.again(func() error {
						i, err := m.b.inode(m.ctx, x.ino)
						if err == nil {
							_, err = m.b.truncate(m.ctx, m.s.attr(i, true), size, nil)
						}
						return err
					})
				}, func(b []byte) []byte {
					return append(bytes.Clone(b), make([]byte, max(0, int(size)-len(b)))...)[:size]
				})
			}
			for k := range 1 + rand.IntN(3) {
				off, b := uint64(0), binary.BigEndian.AppendUint64(nil, num)
				if k > 0 {
					off, b = 8+rand.Uint64N(fileMost-1000), []byte(fmt.Sprintf("<%s %d.%d>", m.name, num, k))
					b = bytes.Repeat(b, 1+rand.IntN(20))
				}
				note(func() error { return m.writeAs(gen, x.ino, off, b) }, func(old []byte) []byte { return grown(bytes.Clone(old), off, b) })
			}
			many := len(file.maybe)
			file.Unlock()
			for _, do := range todo {
				if m.lost.Load() != gen {
					return
				}
				if err := do(); err != nil {
					x.log.Info("a step failed", "machine", m.name, "num", num, "error", err)
					return // the lock stays, until the machine is gone or the session is
				}
			}
			if rand.IntN(10) == 0 {
				time.Sleep(time.Duration(rand.IntN(100)) * time.Millisecond)
				continue // not asked to be made safe
			}
			if err := m.sync(x.ino); err != nil {
				x.log.Info("making it safe failed", "machine", m.name, "num", num, "error", err)
				return
			}
			steps.Add(1)
			x.log.Info("safe", "machine", m.name, "num", num, "journal", m.hasJournal(x.ino))
			if m.hasJournal(x.ino) {
				inJournal.Add(1)
			}
			file.Lock()
			if file.turn != turn {
				file.Unlock()
				return
			}
			for _, does := range file.maybe[:many] {
				file.must = does(file.must)
			}
			file.maybe = file.maybe[many:]
			file.safe = num
			file.Unlock()
		}
		if m.lost.Load() == gen {
			m.again(func() error { return m.l.Unlock(o, name(x.ino), all) })
		}
	}

	var wg sync.WaitGroup
	for k := range 3 {
		wg.Go(func() {
			for life := 0; ctx.Err() == nil; life++ {
				m := newMachine(x.c, fmt.Sprintf("m%d", k), x.log.With("machine", k, "life", life))
				end := time.Now().Add(time.Duration(500+rand.IntN(8000)) * time.Millisecond)
				done := make(chan struct{})
				go func() {
					defer close(done)
					for ctx.Err() == nil && m.ctx.Err() == nil {
						gen := m.lost.Load()
						work(m)
						if m.lost.Load() == gen && m.ctx.Err() == nil && ctx.Err() == nil {
							// It gave up, and may still have the lock: a program that ends. As
							// in Mount.drop, that is given back once all is saved.
							for m.lost.Load() == gen && m.ctx.Err() == nil && ctx.Err() == nil &&
								m.l.Unlock(gonfs.LockOwner{Client: m.name, Owner: "p"}, name(x.ino), gonfs.LockRange{End: 1 << 62}) != nil {
								time.Sleep(20 * time.Millisecond)
							}
						}
						time.Sleep(time.Duration(rand.IntN(30)) * time.Millisecond)
					}
				}()
				for time.Now().Before(end) && ctx.Err() == nil {
					time.Sleep(time.Duration(rand.IntN(1500)) * time.Millisecond)
					switch rand.IntN(4) {
					case 0: // away for a while, with its session or without
						m.cut.Store(true)
						time.Sleep(time.Duration(rand.IntN(2500)) * time.Millisecond)
						if rand.IntN(2) == 0 {
							x.endSession(m.name)
						}
						m.cut.Store(false)
					case 1: // the masters think it is gone
						x.endSession(m.name)
					}
				}
				m.kill()
				<-done
				kills.Add(1)
				if rand.IntN(2) == 0 {
					time.Sleep(time.Duration(rand.IntN(1000)) * time.Millisecond)
					x.endSession(m.name)
				}
			}
		})
	}
	// One that only looks, without the lock.
	wg.Go(func() {
		m := newMachine(x.c, "reader", x.log.With("machine", "reader"))
		defer m.kill()
		for ctx.Err() == nil {
			file.Lock()
			safe := file.safe
			file.Unlock()
			if got, err := m.read(x.ino, 0, 8); err == nil {
				taken.Add(1)
				if at := binary.BigEndian.Uint64(append(got, make([]byte, 8)...)); at < safe {
					bad("a reader sees step %d after %d was made safe", at, safe)
				}
			}
			time.Sleep(time.Duration(rand.IntN(1200)) * time.Millisecond)
		}
	})
	// Chunk servers go down one at a time, and masters.
	wg.Go(func() {
		for ctx.Err() == nil {
			time.Sleep(time.Duration(rand.IntN(1500)) * time.Millisecond)
			if rand.IntN(4) == 0 {
				x.c.NewMaster()
				continue
			}
			s := fmt.Sprintf("s%d", 1+rand.IntN(3))
			x.c.Stop(s)
			time.Sleep(time.Duration(rand.IntN(1000)) * time.Millisecond)
			wipe := rand.IntN(3) == 0
			if wipe {
				x.c.Wipe(s)
			}
			if err := x.c.Start(s); err != nil {
				bad("%v", err)
			}
			for wipe && ctx.Err() == nil { // no other may go down before it isn't needed
				left := false
				for _, j := range x.journals() {
					if slices.Contains(j.Servers, s) && x.c.Keeper().TakeIn(ctx, j.Ino) != nil {
						left = true
					}
				}
				if wipe = left; left {
					time.Sleep(20 * time.Millisecond)
				}
			}
		}
	})
	go func() { // on a busy machine it takes longer to do enough
		time.Sleep(25 * time.Second)
		for ctx.Err() == nil && (steps.Load() < modelSteps || inJournal.Load() < modelSteps/2) {
			time.Sleep(time.Second)
		}
		stop()
	}()
	wg.Wait()
	noise.Store(false)
	if failed.Load() {
		return
	}
	for _, s := range []string{"s1", "s2", "s3"} {
		x.ok(x.c.Start(s))
	}
	for k := range 3 {
		x.endSession(fmt.Sprintf("m%d", k))
	}
	last := x.machine("last")
	got, err := last.read(x.ino, 0, fileMost+100)
	x.ok(err)
	x.ok(file.settle(got))
	t.Logf("%d steps made safe, %d with a journal, %d looks, %d machines gone", steps.Load(), inJournal.Load(), taken.Load(), kills.Load())
	if steps.Load() < modelSteps || inJournal.Load() < modelSteps/2 {
		t.Error("that isn't enough to say anything")
	}
}

func (x *journalTest) endSession(gateway string) {
	x.ending.Lock()
	defer x.ending.Unlock()
	x.log.Info("ending the session", "machine", gateway)
	var id uint64
	x.c.State.View(func(v *meta.View) error {
		for _, s := range v.Sessions() {
			if s.Gateway == gateway {
				id = s.ID
			}
		}
		return nil
	})
	if id != 0 {
		x.c.End(id)
	}
}

// What isn't saved yet is read here without saving it, so that a database that
// looks at what it just wrote doesn't have it all saved each time.
func TestReadHeld(t *testing.T) {
	x := newJournalTest(t, 3, 2)
	a := x.machine("a")
	want := x.steps(a)
	saved := func() uint64 {
		i, err := a.c.Inode(a.ctx, x.ino)
		x.ok(err)
		return i.Version
	}
	x.ok(a.s.flushAll())
	was := saved()
	r := rand.New(rand.NewPCG(1, 2))
	for n := range 60 {
		b := make([]byte, 1+r.IntN(5000))
		for k := range b {
			b[k] = byte(r.Uint32())
		}
		off := uint64(r.IntN(len(want) + 9000*(n%5/4))) // past its end now and then
		x.ok(a.write(x.ino, off, b))
		want = grown(want, off, b)
		for range 4 {
			at := r.IntN(len(want) + 100)
			size := 1 + r.IntN(8000)
			got, err := a.read(x.ino, uint64(at), size)
			x.ok(err)
			if w := want[min(at, len(want)):min(at+size, len(want))]; !bytes.Equal(got, w) {
				t.Fatalf("step %d: %d bytes from %d on aren't what was written, %d of them", n, size, at, len(got))
			}
		}
	}
	if saved() != was {
		t.Error("it was saved to be read")
	}
	x.has(a, want)
	x.ok(a.s.flushAll())
	x.has(a, want)
	x.has(x.machine("b"), want)
}
