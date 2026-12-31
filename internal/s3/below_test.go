// Tests of the client and metadata that writing the S3 server turned up.

package s3

import (
	"bytes"
	"errors"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func TestBelowTruncated(t *testing.T) {
	g, _ := setup(t)
	b, _ := g.c.Bucket(t.Context(), "bkt")
	_, err := g.c.Build(t.Context(), b, io.MultiReader(strings.NewReader("half"), iotest.ErrReader(io.ErrUnexpectedEOF)), false)
	if err == nil {
		t.Error("Build took a cut-off body for a whole one")
	}
}
func TestBelowChangedRemoved(t *testing.T) {
	g, a := setup(t)
	d := random(40 * cs)
	a.want(200, "PUT", "/bkt/k", nil, d)
	i, _ := g.c.Path(t.Context(), "bkt", "k")
	r := g.c.Reader(t.Context(), i, 0, int64(i.Size))
	defer r.Close()
	io.ReadFull(r, make([]byte, 10))
	g.c.WriteAt(t.Context(), i.Ino, []client.Span{{Off: 39 * cs, Data: []byte("changed")}}, 0)
	g.c.RemoveObject(t.Context(), &meta.RemoveObject{Bucket: "bkt", Path: "k"})
	rest, err := io.ReadAll(r)
	if err == nil && !bytes.Equal(rest, d[10:]) {
		t.Error("Reader mixed two versions")
	}
}
func TestBelowPrefix(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/bkt/foo", nil, nil)
	l, _ := g.c.List(t.Context(), &meta.QList{Bucket: "bkt", Prefix: "foobar", Max: 10})
	if len(l.Objects) != 0 {
		t.Error(l.Objects)
	}
}
func TestBelowClearMeta(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/bkt/k", []string{"X-Amz-Meta-A: 1"}, nil)
	i, _ := g.c.Path(t.Context(), "bkt", "k")
	i, _ = g.c.SetAttr(t.Context(), &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Meta: map[string]string{}}})
	if len(i.Meta) != 0 {
		t.Error("not cleared", i.Meta)
	}
}
func TestBelowFolderCond(t *testing.T) {
	g, _ := setup(t)
	for n := range 2 {
		_, err := g.c.Put(t.Context(), &meta.PutObject{Bucket: "bkt", Path: "d/", IfAbsent: true}, &client.Built{})
		if n == 1 && err == nil {
			t.Error("IfAbsent ignored for a folder")
		}
	}
}
func TestBelowUploadGone(t *testing.T) {
	g, a := setup(t)
	b, _ := g.c.Bucket(t.Context(), "bkt")
	id := a.start("/bkt/k")
	g.c.EndUpload(t.Context(), id)
	x, _ := g.c.Build(t.Context(), b, strings.NewReader("x"), true)
	_, err := g.c.Put(t.Context(), &meta.PutObject{Bucket: "bkt", Path: "k", Upload: id}, x)
	if err == nil {
		t.Error("completed an aborted upload")
	}
}
func TestBelowCache(t *testing.T) {
	g := newRig(t, 1<<20)
	a := g.user(meta.User{Name: "root", Admin: true})
	a.want(200, "PUT", "/bkt", nil, nil)
	for range 500 {
		a.want(200, "PUT", "/bkt/k", nil, random(10))
	}
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	if m.HeapAlloc > 200<<20 {
		t.Errorf("%d MiB held after 500 files of 10 bytes", m.HeapAlloc>>20)
	}
}
func TestBelowAvoid(t *testing.T) {
	g, _ := setup(t)
	b, _ := g.c.Bucket(t.Context(), "bkt")
	var n atomic.Int32
	g.fail(func(w string) error {
		if strings.HasPrefix(w, "put:") && n.Add(1) <= 2 {
			return errors.New("once")
		}
		return nil
	})
	s := time.Now()
	x, err := g.c.Build(t.Context(), b, strings.NewReader("x"), true)
	_ = x
	if err != nil {
		t.Error(time.Since(s), err)
	}
}
