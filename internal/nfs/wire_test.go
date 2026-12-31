package nfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/willscott/go-nfs-client/nfs/xdr"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/clienttest"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A small NFS client, which says exactly what is to be sent.

const (
	ok       = 0
	perm     = 1
	noent    = 2
	eio      = 5
	acces    = 13
	exist    = 17
	xdev     = 18
	notdir   = 20
	isdir    = 21
	notempty = 66
	stale    = 70
	jukebox  = 10008
	denied   = 10010
	expired  = 10011
	badState = 10025
	noGrace  = 10033
)

type wire struct {
	t    testing.TB
	mu   sync.Mutex
	c    net.Conn
	cred []byte
	who  uint64 // NFSv4 client
	seq  uint32
}

var xids atomic.Uint32

func enc(v ...any) []byte {
	var b bytes.Buffer
	for _, x := range v {
		if raw, isRaw := x.(raw); isRaw {
			b.Write(raw)
		} else if err := xdr.Write(&b, x); err != nil {
			panic(err)
		}
	}
	return b.Bytes()
}

type raw []byte

func dial(t testing.TB, s *Server, uid, gid uint32, gids ...uint32) *wire {
	c, err := net.Dial("tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &wire{t: t, c: c, cred: enc(uint32(0), fmt.Sprintf("host%d", uid), uid, gid, gids)}
}

func (w *wire) call(prog, vers, proc uint32, body []byte) (*bytes.Reader, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := enc(xids.Add(1), uint32(0), uint32(2), prog, vers, proc, uint32(1), w.cred, uint32(0), uint32(0), raw(body))
	w.c.SetDeadline(time.Now().Add(60 * time.Second))
	if _, err := w.c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(m))|1<<31), m...)); err != nil {
		return nil, err
	}
	var n [4]byte
	if _, err := io.ReadFull(w.c, n[:]); err != nil {
		return nil, err
	}
	r := make([]byte, binary.BigEndian.Uint32(n[:])&^(1<<31))
	if _, err := io.ReadFull(w.c, r); err != nil {
		return nil, err
	}
	if len(r) < 24 || binary.BigEndian.Uint32(r[20:]) != 0 || binary.BigEndian.Uint32(r[8:]) != 0 {
		return nil, fmt.Errorf("the call was refused: %x", r)
	}
	return bytes.NewReader(r[24:]), nil
}

func (w *wire) get(r io.Reader, v ...any) {
	w.t.Helper()
	for _, x := range v {
		if err := xdr.Read(r, x); err != nil {
			w.t.Errorf("short answer: %v", err)
			panic(err)
		}
	}
}

// v3 makes an NFSv3 call and returns its status and the rest.
func (w *wire) v3(proc uint32, args ...any) (uint32, *bytes.Reader) {
	w.t.Helper()
	r, err := w.call(100003, 3, proc, enc(args...))
	if err != nil {
		w.t.Errorf("proc %d: %v", proc, err)
		panic(err)
	}
	var st uint32
	w.get(r, &st)
	return st, r
}

type fattr struct {
	Type, Mode, Nlink, UID, GID uint32
	Size, Used                  uint64
	Rdev                        [2]uint32
	FSID, Fileid                uint64
	Atime, Mtime, Ctime         [2]uint32
}

func (w *wire) post(r io.Reader) *fattr {
	var has bool
	if w.get(r, &has); !has {
		return nil
	}
	a := &fattr{}
	w.get(r, a)
	return a
}

func (w *wire) wcc(r io.Reader) *fattr {
	w.t.Helper()
	var pre bool
	if w.get(r, &pre); pre {
		w.t.Error("attributes from before a change were given")
	}
	return w.post(r)
}

func (w *wire) mount(path string) []byte {
	w.t.Helper()
	r, err := w.call(100005, 3, 1, enc(path))
	if err != nil {
		w.t.Fatal(err)
	}
	var st uint32
	var h []byte
	if w.get(r, &st); st != 0 {
		w.t.Fatalf("mounting %s: %d", path, st)
	}
	w.get(r, &h)
	return h
}

func (w *wire) lookup(dir []byte, name string) ([]byte, uint32) {
	w.t.Helper()
	st, r := w.v3(3, dir, name)
	if st != 0 {
		return nil, st
	}
	var h []byte
	w.get(r, &h)
	return h, 0
}

func (w *wire) attr(h []byte) (*fattr, uint32) {
	st, r := w.v3(1, h)
	if st != 0 {
		return nil, st
	}
	a := &fattr{}
	w.get(r, a)
	return a, 0
}

// sattr is what to set: a mode, and nothing else.
func sattr(mode uint32) raw {
	return enc(true, mode, false, false, false, uint32(0), uint32(0))
}

func size(n uint64) raw { return enc(false, false, false, true, n, uint32(0), uint32(0)) }

func (w *wire) made(st uint32, r io.Reader) ([]byte, *fattr, uint32) {
	if st != 0 {
		return nil, nil, st
	}
	var has bool
	var h []byte
	w.get(r, &has, &h)
	return h, w.post(r), 0
}

func (w *wire) create(dir []byte, name string, mode uint32) ([]byte, *fattr, uint32) {
	return w.made(w.v3(8, dir, name, uint32(0), sattr(mode)))
}

func (w *wire) exclusive(dir []byte, name string, verf uint64) ([]byte, *fattr, uint32) {
	return w.made(w.v3(8, dir, name, uint32(2), verf))
}

func (w *wire) mkdir(dir []byte, name string, mode uint32) ([]byte, *fattr, uint32) {
	return w.made(w.v3(9, dir, name, sattr(mode)))
}

func (w *wire) write(h []byte, off uint64, data []byte, how uint32) (verf uint64, st uint32) {
	st, r := w.v3(7, h, off, uint32(len(data)), how, data)
	if st != 0 {
		return 0, st
	}
	w.wcc(r)
	var n, got uint32
	w.get(r, &n, &got, &verf)
	if int(n) != len(data) || (got != 0) != (how != 0) {
		w.t.Errorf("write: %d of %d bytes, stable %d for %d", n, len(data), got, how)
	}
	return verf, 0
}

func (w *wire) commit(h []byte) (verf uint64, st uint32) {
	st, r := w.v3(21, h, uint64(0), uint32(0))
	if st != 0 {
		return 0, st
	}
	w.wcc(r)
	w.get(r, &verf)
	return verf, 0
}

func (w *wire) read(h []byte, off uint64, n uint32) ([]byte, bool, *fattr, uint32) {
	st, r := w.v3(6, h, off, n)
	if st != 0 {
		return nil, false, nil, st
	}
	a := w.post(r)
	var c uint32
	var eof bool
	var data []byte
	w.get(r, &c, &eof, &data)
	return data, eof, a, 0
}

func (w *wire) all(h []byte) []byte {
	w.t.Helper()
	var out []byte
	for {
		b, eof, _, st := w.read(h, uint64(len(out)), 1<<20)
		if st != 0 {
			w.t.Errorf("read: %d", st)
			return nil
		}
		if out = append(out, b...); eof {
			return out
		}
	}
}

// must fails the test for a status other than wanted.
func must(t testing.TB, got uint32, want uint32, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: status %d, want %d", what, got, want)
	}
}

// ---- NFSv4

type v4res struct {
	op, st uint32
}

// v4 sends a COMPOUND. The answer starts at the first operation's result.
func (w *wire) v4(ops ...raw) (uint32, *bytes.Reader) {
	w.t.Helper()
	body := enc("", uint32(0), uint32(len(ops)))
	for _, o := range ops {
		body = append(body, o...)
	}
	r, err := w.call(100003, 4, 1, body)
	if err != nil {
		w.t.Errorf("compound: %v", err)
		panic(err)
	}
	var st, n uint32
	var tag string
	w.get(r, &st, &tag, &n)
	return st, r
}

func op(n uint32, args ...any) raw { return append(enc(n), enc(args...)...) }

// next reads the head of one operation's result.
func (w *wire) next(r io.Reader, v ...any) uint32 {
	w.t.Helper()
	var h v4res
	w.get(r, &h.op, &h.st)
	if h.st == 0 {
		w.get(r, v...)
	}
	return h.st
}

type stateID struct {
	Seq   uint32
	Other [12]byte
}

// register makes the connection an NFSv4 client.
func (w *wire) register(name string) {
	w.t.Helper()
	st, r := w.v4(op(35, [8]byte{1}, name, uint32(0), "tcp", "127.0.0.1.0.0", uint32(0)))
	must(w.t, st, 0, "SETCLIENTID")
	var confirm [8]byte
	w.next(r, &w.who, &confirm)
	st, _ = w.v4(op(36, w.who, confirm))
	must(w.t, st, 0, "SETCLIENTID_CONFIRM")
}

type opened struct {
	id            stateID
	h             []byte
	before, after uint64
	set           []uint32
}

// open4 opens a name. how is nil to only open it.
func (w *wire) open4(dir []byte, name, owner string, how raw) (*opened, uint32) {
	w.t.Helper()
	return w.open4for(dir, name, owner, 3, how)
}

// open4for opens to read (1), write (2) or both (3).
func (w *wire) open4for(dir []byte, name, owner string, access uint32, how raw) (*opened, uint32) {
	w.t.Helper()
	w.seq++
	create := enc(uint32(0))
	if how != nil {
		create = append(enc(uint32(1)), how...)
	}
	st, r := w.v4(op(22, dir), op(18, w.seq, access, uint32(0), w.who, owner, raw(create), uint32(0), name), op(10))
	if st != 0 {
		return nil, st
	}
	o := &opened{}
	var atomic bool
	var flags, deleg uint32
	w.next(r)
	w.next(r, &o.id, &atomic, &o.before, &o.after, &flags, &o.set, &deleg)
	w.next(r, &o.h)
	if atomic {
		w.t.Error("a change was called atomic")
	}
	return o, 0
}

func unchecked4() raw         { return enc(uint32(0), []uint32{}, []byte{}) }
func guarded4() raw           { return enc(uint32(1), []uint32{}, []byte{}) }
func exclusive4(v uint64) raw { return enc(uint32(2), v) }
func (o *opened) put() raw    { return op(22, o.h) }
func lockArgs(o *opened, who uint64, owner string, write, reclaim bool, off, n uint64) raw {
	kind := uint32(1)
	if write {
		kind = 2
	}
	return op(12, kind, reclaim, off, n, true, uint32(1), o.id, uint32(1), who, owner)
}

func (w *wire) lock4(o *opened, owner string, write bool, off, n uint64) (stateID, uint32) {
	w.t.Helper()
	st, r := w.v4(o.put(), lockArgs(o, w.who, owner, write, false, off, n))
	var id stateID
	if st == 0 {
		w.next(r)
		w.next(r, &id)
	}
	return id, st
}

func (w *wire) write4(o *opened, id stateID, off uint64, data []byte, how uint32) (verf uint64, st uint32) {
	w.t.Helper()
	st, r := w.v4(o.put(), op(38, id, off, how, data))
	if st == 0 {
		var n, c uint32
		w.next(r)
		w.next(r, &n, &c, &verf)
	}
	return verf, st
}

// ---- servers

type site struct {
	cluster *clienttest.Cluster
	s       [2]*Server
	c       [2]*client.Client
	bucket  *meta.Bucket
	fail    atomic.Pointer[func(string) error]
}

func (x *site) failing(fn func(what string) error) {
	if fn == nil {
		x.fail.Store(nil)
	} else {
		x.fail.Store(&fn)
	}
}

var errTest = errors.New("made to fail")

// setup starts two servers on one cluster, whose chunks are 4 KiB.
func setup(t testing.TB) *site { return setupWith(t, Options{}, 5*time.Second) }

func setupWith(t testing.TB, o Options, patience time.Duration) *site {
	t.Helper()
	k, err := clienttest.New(t.TempDir(), 3, 4096)
	if err != nil {
		t.Fatal(err)
	}
	x := &site{cluster: k}
	k.Fail = func(what string) error {
		if f := x.fail.Load(); f != nil {
			return (*f)(what)
		}
		return nil
	}
	o.Listen = "127.0.0.1:0"
	for n := range x.s {
		x.c[n] = client.New(client.Config{Cluster: k, Gateway: fmt.Sprintf("nfs%d", n), Kind: "nfs", Patience: patience,
			OnSessionLost: func() { x.s[n].SessionLost() }})
		if x.s[n], err = Start(x.c[n], o); err != nil {
			t.Fatal(err)
		}
	}
	if x.bucket, err = x.c[0].CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 2, DirMode: 0777}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		x.failing(nil)
		for n := range x.s {
			if err := x.s[n].Close(); err != nil {
				t.Errorf("closing: %v", err)
			}
			x.c[n].Close()
		}
		for _, p := range k.Check() {
			t.Errorf("state: %s", p)
		}
		k.Close()
	})
	return x
}
