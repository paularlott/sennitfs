package clienttest

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	// These send 14 MiB, and then nothing for now.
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
	eventually(t, "that they take all of it", func() bool { return cl.UploadRoom() < cs })
	for _, size := range []int{0, 1, 4096, 4097, 100_000, cs, 3*cs + 1, 40 * cs} {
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
