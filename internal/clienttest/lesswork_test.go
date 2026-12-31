package clienttest

import (
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// The master says where 1000 chunks are at most. What is in others isn't zeros.
func TestReadOfManyChunks(t *testing.T) {
	const cs = 4096
	c, err := New(t.TempDir(), 3, cs)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	data := random(2100*cs + 77)
	w := c.Client("writer")
	defer w.Close()
	b, err := w.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	ino := put(t, w, b, "f", data).Ino
	for name, remember := range map[string]int64{"without a memory": 0, "with a memory": 1 << 20} {
		r := client.New(client.Config{Cluster: c, Gateway: name, Kind: "test", Remember: remember})
		defer r.Close()
		for _, x := range [][2]int{{0, 1000 * cs}, {0, 1001 * cs}, {5, 1000 * cs}, {0, len(data)}, {3*cs + 1, len(data)}, {len(data), 10}} {
			p := bytes.Repeat([]byte{0xee}, x[1])
			n, i, err := r.ReadAt(t.Context(), ino, p, int64(x[0]))
			want := data[x[0]:min(x[0]+x[1], len(data))]
			if err != nil && err != io.EOF || i == nil || !bytes.Equal(p[:n], want) || (err == io.EOF) != (x[0]+x[1] >= len(data)) {
				t.Errorf("%s, %d bytes from %d: %d bytes, right: %v, %v", name, x[1], x[0], n, bytes.Equal(p[:n], want), err)
			}
		}
	}
}

// A small range of a large object is read without all of its chunk, and many in
// order get whole ones.
func TestReaderOfRange(t *testing.T) {
	x := newParts(t, 1<<20, 9<<20+5, client.Config{})
	r := x.c.Client("s3") // without a memory of files
	defer r.Close()
	i, err := r.Inode(t.Context(), x.ino)
	if err != nil {
		t.Fatal(err)
	}
	var whole atomic.Int64
	x.failing(func(what string) error {
		if strings.HasPrefix(what, "get:") {
			whole.Add(1)
		}
		return nil
	})
	read := func(off, n int) {
		t.Helper()
		f := r.Reader(t.Context(), i, int64(off), int64(n))
		defer f.Close()
		if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, x.data[off:off+n]) {
			t.Fatalf("%d bytes from %d: %d bytes, %v", n, off, len(got), err)
		}
	}
	for _, off := range []int{8<<20 + 5000, 3<<20 + 1, 6<<20 - 2000, 0} {
		read(off, 4096)
	}
	// One is across two chunks. Each asks for a part once.
	if parts, all := x.parts(), int(whole.Load()); parts != 5 || all != parts {
		t.Errorf("%d parts were read, and %d chunks in all", parts, all)
	}
	// The S3 gateway asks like this for what is in one chunk.
	p := make([]byte, 4096)
	if _, _, err := r.ReadAt(t.Context(), x.ino, p, 5<<20+9000); err != nil || !bytes.Equal(p, x.data[5<<20+9000:][:4096]) || x.parts() != 6 {
		t.Errorf("%d parts were read: %v", x.parts(), err)
	}
	read(1<<20+3, 5<<20)
	read(0, len(x.data))
	read(len(x.data)-1, 1)
	before := x.parts()
	r2 := x.c.Client("in order")
	defer r2.Close()
	r = r2
	for off := 0; off < 3<<20; off += 64 << 10 {
		read(off, 64<<10)
	}
	if n := x.parts() - before; n > 5 {
		t.Errorf("reading in order got %d parts", n)
	}
}

// Nobody waits for a server that hangs while another has a copy.
func TestReadFromHanging(t *testing.T) {
	x := newParts(t, 64<<10, 40*64<<10, client.Config{})
	stop := make(chan struct{})
	defer close(stop)
	var asked atomic.Int64
	x.failing(func(what string) error {
		if what == "get:s1" {
			asked.Add(1)
			<-stop
		}
		return nil
	})
	began := time.Now()
	x.read(0, len(x.data))
	if d := time.Since(began); d > 8*time.Second {
		t.Errorf("it took %v", d)
	}
	n := asked.Load()
	if n == 0 {
		t.Fatal("it was never asked")
	}
	// A moment later it isn't asked first any more.
	r := client.New(client.Config{Cluster: x.c, Gateway: "again", Kind: "test"})
	defer r.Close()
	p := make([]byte, len(x.data))
	if _, _, err := r.ReadAt(t.Context(), x.ino, p, 0); err != nil && err != io.EOF || !bytes.Equal(p, x.data) {
		t.Fatal(err)
	}
	n = asked.Load()
	if _, _, err := r.ReadAt(t.Context(), x.ino, p, 0); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if asked.Load() != n {
		t.Error("the one that hangs was asked first again")
	}
}

// The first copy hangs and the second is damaged: the third is read. If all hang,
// it ends when the caller gives up, and nothing stays behind.
func TestReadFromHangingAndDamaged(t *testing.T) {
	c, err := New(t.TempDir(), 3, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	w := c.Client("writer")
	defer w.Close()
	b, err := w.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 3})
	if err != nil {
		t.Fatal(err)
	}
	data := random(64 << 10)
	ino := put(t, w, b, "f", data).Ino
	var asked atomic.Int64
	var all atomic.Bool
	stop := make(chan struct{})
	c.Fail = func(what string) error {
		if strings.HasPrefix(what, "get:") {
			switch n := asked.Add(1); {
			case n == 1 || all.Load():
				<-stop
			case n == 2:
				return chunkstore.ErrCorrupt
			}
		}
		return nil
	}
	p := make([]byte, len(data))
	r := c.Client("reader")
	defer r.Close()
	if _, _, err := r.ReadAt(t.Context(), ino, p, 0); err != io.EOF || !bytes.Equal(p, data) {
		t.Fatal(err)
	}
	c.mu.Lock()
	bad := len(c.Bad)
	c.mu.Unlock()
	if bad != 1 {
		t.Errorf("%d copies were reported", bad)
	}
	all.Store(true)
	before := runtime.NumGoroutine()
	for n := range 20 {
		r := c.Client(fmt.Sprint("again", n))
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		began := time.Now()
		if _, _, err := r.ReadAt(ctx, ino, p, 0); err == nil || time.Since(began) > 2*time.Second {
			t.Errorf("%v after %v", err, time.Since(began))
		}
		cancel()
		r.Close()
	}
	close(stop)
	eventually(t, "that no goroutines are left", func() bool { return runtime.NumGoroutine() <= before+3 })
}

// A file that changes between the parts that a large read is made of is never
// read as a mixture.
func TestReadOfManyChunksWhileChanged(t *testing.T) {
	const cs = 4096
	c, err := New(t.TempDir(), 3, cs)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	w, r := c.Client("writer"), c.Client("reader")
	defer w.Close()
	defer r.Close()
	b, err := w.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{1}, 1500*cs)
	ino := put(t, w, b, "f", data).Ino
	var asked atomic.Int64
	c.Fail = func(what string) error {
		if what == "after:query:pieces" && asked.Add(1) == 1 { // the first 1000 are known now
			_, err := w.WriteAt(context.Background(), ino, []client.Span{{Off: 0, Data: []byte{2}}, {Off: 1400 * cs, Data: []byte{2}}}, 5)
			return err
		}
		return nil
	}
	p := make([]byte, len(data))
	if n, _, err := r.ReadAt(t.Context(), ino, p, 0); err != io.EOF || n != len(p) {
		t.Fatal(n, err)
	}
	if asked.Load() < 3 || p[0] != p[1400*cs] || p[0] != 2 {
		t.Errorf("it asked %d times, and has %d and %d", asked.Load(), p[0], p[1400*cs])
	}
}

// A length that is said and isn't right does no harm.
func TestBuildSized(t *testing.T) {
	const cs = 64 << 10
	x := newParts(t, cs, 1, client.Config{})
	b, err := x.w.Bucket(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{0, 1, 511, 512, 513, 4096, 4097, cs - 1, cs, cs + 1, 3 * cs, 20*cs + 5} {
		data := random(size)
		for _, said := range []int{-1, 0, 1, size - 1, size, size + 1, 10 * size, cs} {
			for name, r := range map[string]io.Reader{"at once": bytes.NewReader(data), "byte by byte": iotest.OneByteReader(bytes.NewReader(data)),
				"with the end": iotest.DataErrReader(bytes.NewReader(data))} {
				if name == "byte by byte" && size > 2*cs {
					continue
				}
				got, err := x.w.Build(t.Context(), b, client.Sized(r, int64(said)), false)
				if err != nil {
					t.Fatal(err)
				}
				if got.Size != int64(size) || got.MD5 != md5.Sum(data) {
					t.Errorf("%d bytes said to be %d, %s: %d", size, said, name, got.Size)
				}
				x.w.Discard(got)
			}
		}
	}
}

// Many uploads at once share memory, and none waits for another that is stuck.
func TestUploadsShareMemory(t *testing.T) {
	const cs = 1 << 20
	c, err := New(t.TempDir(), 3, cs)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cl := c.Client("s3")
	defer cl.Close()
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	// These send 14 MiB, and then nothing for now. What they store isn't recorded
	// yet, so they don't give back what they hold.
	record := make(chan struct{})
	c.Fail = func(what string) error {
		if what == "command:patch" {
			<-record
		}
		return nil
	}
	var stuck sync.WaitGroup
	data := random(14 * cs)
	var ends []*io.PipeWriter
	for range 12 {
		pr, pw := io.Pipe()
		ends = append(ends, pw)
		stuck.Go(func() {
			x, err := cl.Build(t.Context(), b, pr, false)
			if err != nil || x.Size != int64(len(data)) {
				t.Error(err)
			}
			cl.Discard(x)
			cl.Discard(x) // twice does no harm
		})
		stuck.Go(func() { pw.Write(data) })
	}
	for began := time.Now(); cl.UploadRoom() >= cs; time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > time.Minute {
			t.Fatal("they never take all of it")
		}
	}
	for _, size := range []int{0, 1, 4096, 4097, 100_000, cs - 1, 3*cs + 1, 32 * cs, 40 * cs} {
		if size == 3*cs+1 { // the smaller ones work also now that there is none left
			close(record)
		}
		want := random(size)
		i := put(t, cl, b, "f", want)
		if got, err := io.ReadAll(cl.Reader(t.Context(), i, 0, int64(i.Size))); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%d bytes: %d came back, %v", size, len(got), err)
		}
	}
	for _, pw := range ends {
		pw.Close()
	}
	stuck.Wait()
	if _, err := cl.Build(t.Context(), b, io.MultiReader(bytes.NewReader(data), broken{}), false); err == nil {
		t.Error("an upload that was cut off worked")
	}
	if n := cl.UploadRoom(); n != 128<<20 {
		t.Errorf("%d bytes weren't given back", 128<<20-n)
	}
}

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// What is written as whole chunks isn't copied, and the rest still has all that
// was in the file.
func TestWriteOfWholeChunks(t *testing.T) {
	const cs = 64 << 10
	c, err := New(t.TempDir(), 3, cs)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	w := c.Client("writer")
	defer w.Close()
	b, err := w.CreateBucket(t.Context(), &meta.CreateBucket{Name: "demo", Copies: 2})
	if err != nil {
		t.Fatal(err)
	}
	model := random(5*cs + 100)
	ino := put(t, w, b, "f", model).Ino
	write := func(name string, spans ...client.Span) {
		t.Helper()
		for _, s := range spans {
			end := int(s.Off) + len(s.Data)
			model = append(model, make([]byte, max(end-len(model), 0))...)
			copy(model[s.Off:], s.Data)
		}
		if _, err := w.WriteAt(t.Context(), ino, spans, 1); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		r := c.Client("reader")
		defer r.Close()
		for who, cl := range map[string]*client.Client{"writer": w, "another": r} {
			p := make([]byte, len(model)+10)
			n, _, err := cl.ReadAt(t.Context(), ino, p, 0)
			if err != nil && err != io.EOF || !bytes.Equal(p[:n], model) {
				t.Errorf("%s, read by the %s: %d of %d bytes, %v", name, who, n, len(model), err)
			}
		}
	}
	write("a whole chunk", client.Span{Off: cs, Data: random(cs)})
	write("several in one", client.Span{Off: 2 * cs, Data: random(3 * cs)})
	write("two for the same", client.Span{Off: cs, Data: random(cs)}, client.Span{Off: cs, Data: random(cs)})
	write("a whole one and a part of it", client.Span{Off: cs, Data: random(cs)}, client.Span{Off: cs + 5, Data: random(30_000)})
	write("the beginning only", client.Span{Off: 0, Data: random(cs - 1)})
	write("the last, longer", client.Span{Off: 5 * cs, Data: random(20_000)})
	write("the last, not all", client.Span{Off: 5 * cs, Data: random(15_000)})
	write("after a gap", client.Span{Off: 9 * cs, Data: random(cs)})
}
