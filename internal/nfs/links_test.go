package nfs

import (
	"bytes"
	"testing"
)

const (
	tBlk, tChr, tSock, tFifo = 3, 4, 6, 7
	notSame                  = 10007 // BADTYPE
)

func (w *wire) link(h, dir []byte, name string) uint32 {
	w.t.Helper()
	st, r := w.v3(15, h, dir, name)
	w.post(r)
	w.wcc(r)
	if r.Len() > 0 {
		w.t.Errorf("%d bytes after the answer", r.Len())
	}
	return st
}

func (w *wire) mknod(dir []byte, name string, kind, mode uint32, rdev ...uint32) ([]byte, *fattr, uint32) {
	w.t.Helper()
	args := []any{dir, name, kind, sattr(mode)}
	for _, n := range rdev {
		args = append(args, n)
	}
	return w.made(w.v3(11, args...))
}

func TestLink(t *testing.T) {
	p := folks(t)
	d, _, _ := p.root.mkdir(p.top, "d", 0777)
	p.root.set(d, sattr(0777))
	shut, _, _ := p.root.mkdir(p.top, "shut", 0755)
	h := p.file(t, d, "f", 0644)
	_, st := p.owner.write(h, 0, []byte("content"), 0) // not saved yet
	must(t, st, ok, "write")
	must(t, p.group.link(h, d, "g"), ok, "link by another, through another server")
	for n, w := range []*wire{p.owner, p.group} {
		g, st := w.lookup(d, "g")
		must(t, st, ok, "lookup")
		a, _ := w.attr(g)
		if !bytes.Equal(g, h) || a.Nlink != 2 || a.UID != 1 {
			t.Errorf("%d: g is %+v", n, a)
		}
	}
	p.owner.commit(h)
	if got := p.group.all(h); string(got) != "content" {
		t.Errorf("read %q", got)
	}
	must(t, p.other.link(h, shut, "x"), acces, "into a folder one can't write")
	must(t, p.root.link(d, p.top, "x"), isdir, "of a folder")
	must(t, p.root.link(h, d, "g"), exist, "over a name")
	must(t, p.root.link(h, p.root.mount("/"), "x"), acces, "into the root")
	st, _ = p.root.v3(12, d, "f")
	must(t, st, ok, "remove")
	if a, st := p.group.attr(h); st != ok || a.Nlink != 1 {
		t.Errorf("with one name left: %+v, %d", a, st)
	}

	// NFSv4: PUTFH, SAVEFH, PUTFH, LINK, GETATTR of the number of names.
	st, r := p.owner.v4(op(22, h), op(32), op(22, d), op(11, "four"), op(22, h), op(9, []uint32{0, 1 << 3}))
	must(t, st, ok, "v4 link")
	p.owner.next(r)
	p.owner.next(r)
	p.owner.next(r)
	var atomic bool
	var before, after uint64
	p.owner.next(r, &atomic, &before, &after)
	if before == after {
		t.Error("the folder doesn't show as changed")
	}
	p.owner.next(r)
	var mask []uint32
	var vals []byte
	p.owner.next(r, &mask, &vals)
	if !bytes.Equal(vals, enc(uint32(2))) {
		t.Errorf("it has %x names", vals)
	}
	st, _ = p.owner.v4(op(22, d), op(11, "five"))
	must(t, st, 10020, "v4 link of nothing")
	st, _ = p.owner.v4(op(22, d), op(32), op(11, "five"))
	must(t, st, isdir, "v4 link of a folder")
	st, _ = p.other.v4(op(22, h), op(32), op(22, shut), op(11, "x"))
	must(t, st, acces, "v4 link into a folder one can't write")
}

func TestSpecialFiles(t *testing.T) {
	p := folks(t)
	for _, c := range []struct {
		who  *wire
		name string
		kind uint32
		rdev []uint32
		want uint32
	}{
		{p.owner, "fifo", tFifo, nil, ok},
		{p.owner, "sock", tSock, nil, ok},
		{p.root, "chr", tChr, []uint32{1, 3}, ok},
		{p.root, "blk", tBlk, []uint32{259, 70000}, ok},
		{p.owner, "mine", tChr, []uint32{1, 3}, perm},
		{p.root, "file", 1, nil, notSame},
		{p.owner, "fifo", tFifo, nil, exist},
	} {
		if c.want == ok || c.want == exist {
			p.root.set(p.top, sattr(0777))
		}
		_, a, st := c.who.mknod(p.top, c.name, c.kind, 0640, c.rdev...)
		must(t, st, c.want, c.name)
		if st != ok {
			continue
		}
		if a.Type != c.kind || a.Mode != 0640 || c.rdev != nil && !bytes.Equal(enc(a.Rdev), enc([2]uint32(c.rdev))) {
			t.Errorf("%s is %+v", c.name, a)
		}
	}
	// NFSv4: CREATE, GETATTR of the type and the device's number.
	st, r := p.root.v4(op(22, p.top), op(6, uint32(tChr), uint32(5), uint32(6), "chr4", []uint32{0, 2}, enc(uint32(0600))), op(9, []uint32{2, 1 << 9}))
	must(t, st, ok, "v4 create")
	p.root.next(r)
	var atomic bool
	var before, after uint64
	var set, mask []uint32
	var vals []byte
	p.root.next(r, &atomic, &before, &after, &set)
	p.root.next(r, &mask, &vals)
	if !bytes.Equal(vals, enc(uint32(tChr), uint32(5), uint32(6))) {
		t.Errorf("it is %x", vals)
	}
	st, _ = p.owner.v4(op(22, p.top), op(6, uint32(tFifo), "fifo4", []uint32{}, []byte{}))
	must(t, st, ok, "v4 fifo")
	st, _ = p.owner.v4(op(22, p.top), op(6, uint32(tBlk), uint32(5), uint32(6), "blk4", []uint32{}, []byte{}))
	must(t, st, perm, "v4 device of a user")
}

// The time of access is what somebody set, and else that of the last change.
func TestAccessTime(t *testing.T) {
	p := folks(t)
	h := p.file(t, p.top, "f", 0644)
	if a, _ := p.owner.attr(h); a.Atime != a.Mtime {
		t.Errorf("a new file: %+v", a)
	}
	both := enc(false, false, false, false, uint32(2), uint32(100), uint32(5), uint32(2), uint32(200), uint32(6))
	must(t, p.owner.set(h, both), ok, "times")
	is := func(what string, at, mt [2]uint32) {
		t.Helper()
		for _, w := range []*wire{p.owner, p.other} {
			if a, _ := w.attr(h); a.Atime != at || a.Mtime != mt {
				t.Errorf("%s: %+v", what, a)
			}
		}
	}
	is("both set", [2]uint32{100, 5}, [2]uint32{200, 6})
	must(t, p.owner.set(h, enc(false, false, false, false, uint32(0), uint32(2), uint32(300), uint32(7))), ok, "mtime")
	is("mtime set", [2]uint32{100, 5}, [2]uint32{300, 7})
	must(t, p.owner.set(h, enc(false, false, false, false, uint32(2), uint32(400), uint32(8), uint32(0))), ok, "atime")
	is("atime set", [2]uint32{400, 8}, [2]uint32{300, 7})
}
