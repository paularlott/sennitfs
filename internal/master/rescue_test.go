package master_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkd"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// lab is masters and chunk servers in this process, talking over TLS. The first
// master that is ready is chosen, once a majority is: as gossip does.
type lab struct {
	t       testing.TB
	dir     string
	key     wire.ClusterKey
	rings   map[int]wire.Ring // of masters that have others than key
	peers   []wire.Peer
	mu      sync.Mutex
	masters []*running
	chunks  []*chunkd.Server
	log     *slog.Logger
	timing  meta.Timing
	delete  time.Duration
	change  func(*master.Config) // before a master is started, if set
}

type running struct {
	id    string
	lab   *lab
	m     *master.Master
	srv   *http.Server
	ready atomic.Bool
	size  atomic.Int32
}

func (r *running) Size(n int)    { r.size.Store(int32(n)) }
func (r *running) Forget(string) {}

func (r *running) Stand(yes bool) { r.ready.Store(yes) }
func (r *running) Chosen() bool {
	return r.Leader() == r.id
}
func (r *running) Leader() (id string) {
	r.lab.mu.Lock()
	defer r.lab.mu.Unlock()
	n := 0
	for i := len(r.lab.masters) - 1; i >= 0; i-- {
		if x := r.lab.masters[i]; x != nil && x.ready.Load() {
			id = r.lab.peers[i].ID
			n++
		}
	}
	if n <= int(r.size.Load())/2 {
		return ""
	}
	return id
}
func (r *running) OnChange(func())           {}
func (r *running) List() []meta.MemberStatus { return nil }

func (l *lab) remote() *wire.Remote { return l.remoteAs(l.root()) }

func (l *lab) root() *wire.PartKey { return l.holder(wire.Ring{l.key}) }

func (l *lab) holder(r wire.Ring) *wire.PartKey {
	p, err := r.Part()
	if err != nil {
		l.t.Fatal(err)
	}
	return p
}

func (l *lab) remoteAs(p *wire.PartKey) *wire.Remote {
	c := l.callerAs(p)
	d, err := wire.NewDirectory(c, l.peers, "", l.log)
	if err != nil {
		l.t.Fatal(err)
	}
	return wire.NewRemote(c, d)
}

// add makes a master one of the cluster's.
func (l *lab) add(i int) {
	l.t.Helper()
	r := l.remote()
	l.wait("a master to be added", func() bool {
		var x wire.ChangedMasters
		return r.Ask(l.t.Context(), "/master/change", &wire.ChangeMasters{Add: l.peers[i]}, &x) == nil && x.Done
	})
}

func address(t testing.TB) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func (l *lab) serve(addr string, mux *http.ServeMux, p *wire.PartKey, door *wire.Door) *http.Server {
	server, _, err := p.TLS()
	if err != nil {
		l.t.Fatal(err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		l.t.Fatal(err)
	}
	return wire.Serve(ln, mux, server, door, l.log)
}

func (l *lab) caller() *wire.Caller { return l.callerAs(l.root()) }

func (l *lab) callerAs(p *wire.PartKey) *wire.Caller {
	_, c, err := p.TLS()
	if err != nil {
		l.t.Fatal(err)
	}
	return wire.NewCaller(c)
}

func newLab(t testing.TB, masters, chunks int) *lab {
	l := &lab{t: t, dir: t.TempDir(), key: wire.NewClusterKey(), log: slog.New(slog.DiscardHandler), delete: time.Hour,
		timing: meta.Timing{Ticket: int64(time.Hour), Unused: int64(time.Hour), Session: int64(time.Minute), Removed: int64(time.Hour), Build: int64(time.Hour)}}
	if testing.Verbose() {
		l.log = slog.New(slog.NewTextHandler(t.Output(), nil))
	}
	for i := range masters {
		l.peers = append(l.peers, wire.Peer{ID: fmt.Sprintf("m%d", i+1), Addr: address(t)})
	}
	l.masters = make([]*running, masters)
	for i := range masters {
		l.start(i)
	}
	for i := range chunks {
		l.chunk(fmt.Sprintf("c%d", i+1), l.root())
	}
	t.Cleanup(func() {
		for i := range l.masters {
			l.stop(i)
		}
	})
	return l
}

// chunk starts a chunk server with a key.
func (l *lab) chunk(name string, p *wire.PartKey) (addr string, stop func()) {
	t := l.t
	addr = address(t)
	s, err := chunkd.New(chunkd.Config{Name: name, Machine: name, Addr: addr, State: filepath.Join(l.dir, name), Disks: []string{filepath.Join(l.dir, name, "disk")},
		MinFree: 1, Remote: l.remoteAs(p), Logger: l.log, Scrub: -1, HelloEvery: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := l.serve(addr, mux, p, &wire.Door{Chunks: s.Admit, Key: p})
	s.Start()
	l.chunks = append(l.chunks, s)
	stop = sync.OnceFunc(func() { srv.Close(); s.Close() })
	t.Cleanup(stop)
	return addr, stop
}

func (l *lab) data(i int) string { return filepath.Join(l.dir, l.peers[i].ID) }

func (l *lab) start(i int) {
	ring := l.rings[i]
	if ring == nil {
		ring = wire.Ring{l.key}
	}
	own := l.holder(ring)
	conf := master.Config{ID: l.peers[i].ID, Addr: l.peers[i].Addr, Masters: l.peers, Dir: l.data(i), FlushEvery: time.Second, Keys: ring, Caller: l.callerAs(own), Logger: l.log,
		Init: meta.Init{ChunkSize: 1 << 20, Timing: l.timing}, Timing: master.Timing{ScanEvery: time.Second, LeftoverWait: 2 * time.Second, DeleteWait: l.delete}}
	if l.change != nil {
		l.change(&conf)
	}
	m, err := master.New(conf)
	if err != nil {
		l.t.Fatal(err)
	}
	r := &running{id: l.peers[i].ID, lab: l, m: m}
	mux := http.NewServeMux()
	m.Register(mux)
	r.srv = l.serve(l.peers[i].Addr, mux, own, &wire.Door{Masters: m.Admit, Key: own})
	l.mu.Lock()
	l.masters[i] = r
	l.mu.Unlock()
	m.Start(r)
}

func (l *lab) stop(i int) {
	if r := l.masters[i]; r != nil {
		r.srv.Close()
		r.m.Close()
		l.mu.Lock()
		l.masters[i] = nil
		l.mu.Unlock()
	}
}

func (l *lab) client(name string) *client.Client { return l.clientAs(name, l.root()) }

func (l *lab) clientAs(name string, p *wire.PartKey) *client.Client {
	c := client.New(client.Config{Cluster: l.remoteAs(p), Gateway: name, Kind: "test", Patience: 40 * time.Second, Logger: l.log})
	l.t.Cleanup(func() { c.Close() })
	return c
}

func (l *lab) wait(what string, ok func() bool) {
	l.t.Helper()
	for range 400 {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	l.t.Fatal("waited too long for " + what)
}

func (l *lab) copy(i int) *os.File {
	f, err := os.Create(filepath.Join(l.dir, "copy"))
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { f.Close() })
	r, err := l.caller().Do(l.t.Context(), http.MethodGet, l.peers[i].Addr, "/master/copy", nil)
	if err != nil {
		l.t.Fatal(err)
	}
	defer r.Body.Close()
	if _, err := io.Copy(f, r.Body); err != nil {
		l.t.Fatal(err)
	}
	return f
}

func (l *lab) damaged() (d wire.Damaged) {
	l.t.Helper()
	for _, p := range l.peers {
		if l.caller().Call(l.t.Context(), p.Addr, "/master/damaged", &wire.QDamaged{Max: 10}, &d) == nil {
			return d
		}
	}
	return d
}

func put(t *testing.T, c *client.Client, path, content string) {
	t.Helper()
	b, err := c.Bucket(t.Context(), "files")
	if err != nil {
		t.Fatal(err)
	}
	x, err := c.Build(t.Context(), b, strings.NewReader(content), false)
	if err != nil {
		t.Fatal(path, err)
	}
	if _, err := c.Put(t.Context(), &meta.PutObject{Bucket: "files", Path: path}, x); err != nil {
		t.Fatal(path, err)
	}
}

func get(t *testing.T, c *client.Client, path string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	i, err := c.Path(ctx, "files", path)
	if err != nil {
		return "", err
	}
	r := c.Reader(ctx, i, 0, int64(i.Size))
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), err
}

func TestRescue(t *testing.T) {
	t.Parallel()
	l := newLab(t, 3, 3)
	l.timing.Unused, l.timing.Removed, l.delete = int64(time.Second), int64(time.Second), time.Second // for the masters below
	for i := range l.masters {
		l.stop(i)
	}
	for i := range l.masters {
		l.start(i)
	}
	c := l.client("gateway")
	if _, err := c.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutUser(t.Context(), meta.User{Name: "ann", Key: "ann"}, "her secret"); err != nil {
		t.Fatal(err)
	}
	key := func() string {
		k, err := c.SigningKey(t.Context(), &meta.QSigningKey{AccessKey: "ann", Date: "20261230", Region: "r", Service: "s3"})
		if err != nil {
			t.Fatal(err)
		}
		return string(k.Key)
	}
	was := key()
	put(t, c, "kept", "kept content")
	put(t, c, "changed", "content that goes")
	kept, err := c.Path(t.Context(), "files", "kept")
	if err != nil {
		t.Fatal(err)
	}
	lock := meta.Lock{Client: "x", Owner: "y", End: 9, Exclusive: true}
	if err := c.Lock(t.Context(), kept.Ino, lock); err != nil {
		t.Fatal(err)
	}
	f := l.copy(1)

	put(t, c, "changed", "newer content")
	put(t, c, "later", "made after the copy")
	later, err := c.Path(t.Context(), "files", "later")
	if err != nil {
		t.Fatal(err)
	}
	chunks := func() (n uint64) {
		s, err := c.Status(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range s.Servers {
			for _, d := range x.DiskStats {
				n += d.Chunks
			}
		}
		return n
	}
	time.Sleep(time.Second)                                               // until all chunk servers have told of the last ones
	l.wait("the old content to go", func() bool { return chunks() == 6 }) // three chunks on two servers each

	old := make([]string, 3)
	for i := range l.masters {
		l.stop(i)
		old[i] = l.data(i) + ".old"
		if err := os.Rename(l.data(i), old[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := master.Rescue(l.data(0), "m1", l.peers[0].Addr, f, wire.Ring{l.key}, l.log); err != nil {
		t.Fatal(err)
	}
	if err := master.Rescue(l.data(0), "m1", l.peers[0].Addr, f, wire.Ring{l.key}, l.log); err == nil {
		t.Fatal("wrote over a master's data")
	}
	for i := range l.masters {
		l.start(i)
	}
	if s, err := c.Status(t.Context()); err != nil || len(s.Masters) != 1 || len(s.Single()) == 0 {
		t.Fatalf("not one master, or that isn't said: %+v, %v", s.Masters, err)
	}
	l.add(1)
	l.add(2)

	// The chunk servers went on running. That they had this once mustn't count.
	other := l.client("another")
	put(t, other, "again", "content that goes")
	if s, err := get(t, other, "again"); err != nil || s != "content that goes" {
		t.Fatalf("stored again: %q, %v", s, err)
	}
	if err := other.Lock(t.Context(), kept.Ino, lock); err != nil {
		t.Error("a lock from before still counts:", err)
	}
	if s, err := get(t, c, "kept"); err != nil || s != "kept content" {
		t.Fatalf("from the copy: %q, %v", s, err)
	}
	if i, err := c.Path(t.Context(), "files", "kept"); err != nil || i.Ino != kept.Ino || i.Mtime != kept.Mtime {
		t.Errorf("%+v isn't %+v: %v", i, kept, err)
	}
	if _, err := get(t, c, "later"); meta.CodeOf(err) != meta.NoEntry {
		t.Error("made after the copy:", err)
	}
	if key() != was {
		t.Error("the user's secret is another")
	}
	put(t, c, "new", "written since")
	i, err := c.Path(t.Context(), "files", "new")
	if err != nil || i.Ino <= later.Ino || i.Version <= later.Version {
		t.Errorf("numbers are used again: %+v after %+v, %v", i, later, err)
	}

	// What isn't in the copy stays, for longer than other leftovers.
	var d wire.Damaged
	defer func() {
		if t.Failed() {
			t.Logf("%+v, chunks %d", d, chunks())
		}
	}()
	l.wait("the look through the chunks", func() bool { d = l.damaged(); return d.Unknown == 2 })
	time.Sleep(6 * time.Second)
	if d = l.damaged(); d.Unknown != 2 || d.Files != 0 || len(d.Unchecked) > 0 {
		t.Errorf("%+v", d)
	}

	// An old master isn't let in, and stops. Neither are two, who were a majority.
	for _, back := range [][]int{{2}, {1, 2}} {
		for _, i := range back {
			l.stop(i)
			if err := os.Rename(l.data(i), l.data(i)+fmt.Sprint(".new", len(back))); err != nil {
				t.Fatal(err)
			}
			if err := os.CopyFS(l.data(i), os.DirFS(old[i])); err != nil {
				t.Fatal(err)
			}
			os.Remove(filepath.Join(l.data(i), "state", "LOCK"))
			l.start(i)
		}
		for _, i := range back {
			l.wait("an old master to stop", func() bool { return l.masters[i].m.Node().Failed() != nil })
			if _, active := l.masters[i].m.Node().Active(); active {
				t.Error("an old master is active")
			}
		}
		if len(back) == 1 {
			if s, err := get(t, c, "new"); err != nil || s != "written since" {
				t.Fatalf("with an old master there: %q, %v", s, err)
			}
			put(t, c, "more", "with two of three")
		}
	}
	if l.masters[0].m.Node().Failed() != nil {
		t.Error("the rescued master stopped for old ones")
	}
}

// Files whose chunks were deleted after the copy are named.
func TestRescueDamaged(t *testing.T) {
	t.Parallel()
	l := newLab(t, 1, 2)
	l.stop(0)
	l.timing.Unused, l.timing.Removed, l.delete = int64(time.Second), int64(time.Second), time.Second
	l.start(0)
	c := l.client("gateway")
	if _, err := c.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 2}); err != nil {
		t.Fatal(err)
	}
	put(t, c, "some/folder/changed", "content that goes")
	put(t, c, "kept", "kept content")
	f := l.copy(0)
	put(t, c, "some/folder/changed", "newer content")
	time.Sleep(time.Second)
	l.wait("the old content to go", func() bool {
		s, err := c.Status(t.Context())
		return err == nil && s.Servers[0].DiskStats[0].Chunks == 2 && s.Servers[1].DiskStats[0].Chunks == 2
	})
	l.stop(0)
	os.RemoveAll(l.data(0))
	if err := master.Rescue(l.data(0), "m1", l.peers[0].Addr, f, wire.Ring{l.key}, l.log); err != nil {
		t.Fatal(err)
	}
	l.start(0)
	l.wait("the damage to be known", func() bool { d := l.damaged(); return d.Files > 0 && len(d.Unchecked) == 0 })
	if d := l.damaged(); d.Files != 1 || len(d.Paths) != 1 || d.Paths[0] != "files/some/folder/changed" || d.Unknown != 1 {
		t.Errorf("%+v", d)
	}
	if s, err := get(t, c, "kept"); err != nil || s != "kept content" {
		t.Errorf("%q, %v", s, err)
	}
	put(t, c, "some/folder/changed", "content that goes") // which mends it
	if d := l.damaged(); d.Files != 0 {
		t.Errorf("%+v", d)
	}
}

// Whatever is changed or missing in a copy, or with another key, it is refused.
func TestCopyChecked(t *testing.T) {
	l := newLab(t, 1, 0)
	l.wait("a master", func() bool { return l.damagedOK() })
	f := l.copy(0)
	if _, err := master.CheckCopy(f, wire.Ring{l.key}); err != nil {
		t.Fatal(err)
	}
	if _, err := master.CheckCopy(f, wire.Ring{wire.NewClusterKey()}); err == nil {
		t.Error("another cluster's")
	}
	whole, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	try := func(what string, b []byte) {
		g, err := os.Create(filepath.Join(l.dir, "bad"))
		if err != nil {
			t.Fatal(err)
		}
		defer g.Close()
		g.Write(b)
		if _, err := master.CheckCopy(g, wire.Ring{l.key}); err == nil {
			t.Error(what, "wasn't noticed")
		}
	}
	for n := 0; n < len(whole); n += 7 {
		try(fmt.Sprint("cut at ", n), whole[:n])
		b := append([]byte{}, whole...)
		b[n] ^= 4
		try(fmt.Sprint("a change at ", n), b)
	}
}

func (l *lab) damagedOK() bool {
	return l.caller().Call(l.t.Context(), l.peers[0].Addr, "/master/damaged", &wire.QDamaged{}, nil) == nil
}
