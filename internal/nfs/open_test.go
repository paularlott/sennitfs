package nfs

import (
	"testing"
)

// open4deny opens and keeps others from reading (1), writing (2) or both (3).
func (w *wire) open4deny(dir []byte, name, owner string, access, deny uint32, how raw) (*opened, uint32) {
	w.t.Helper()
	w.seq++
	create := enc(uint32(0))
	if how != nil {
		create = append(enc(uint32(1)), how...)
	}
	st, r := w.v4(op(22, dir), op(18, w.seq, access, deny, w.who, owner, raw(create), uint32(0), name), op(10))
	if st != 0 {
		return nil, st
	}
	o := &opened{}
	var atomic bool
	var flags, deleg uint32
	w.next(r)
	w.next(r, &o.id, &atomic, &o.before, &o.after, &flags, &o.set, &deleg)
	w.next(r, &o.h)
	return o, 0
}

func (w *wire) cut4(h []byte, id stateID, n uint64) uint32 {
	w.t.Helper()
	st, _ := w.v4(op(22, h), op(34, id, []uint32{1 << 4}, []byte(enc(n))))
	return st
}

func sized4(n uint64) raw { return enc(uint32(0), []uint32{1 << 4}, []byte(enc(n))) }

// Nobody who may not write empties a file, whichever way they ask, and also not
// its owner.
func TestCutWithoutPermission(t *testing.T) {
	p := folks(t)
	p.root.set(p.top, sattr(0777))
	h := p.file(t, p.top, "f", 0666)
	_, st := p.owner.write(h, 0, []byte("content"), 2)
	must(t, st, ok, "write")
	must(t, p.owner.set(h, sattr(0444)), ok, "chmod")
	const openMode = 10038
	none, all := stateID{}, stateID{Seq: ^uint32(0)}
	for i := range all.Other {
		all.Other[i] = 0xff
	}
	for who, w := range map[string]*wire{"owner": p.owner, "group": p.group, "other": p.other} {
		o, st := w.open4for(p.top, "f", "r", 1, nil)
		must(t, st, ok, who+": open to read")
		must(t, w.cut4(h, o.id, 0), openMode, who+": SETATTR with an open to read")
		_, st = w.write4(o, o.id, 0, []byte("x"), 0)
		must(t, st, openMode, who+": WRITE with it")
		must(t, w.cut4(h, none, 0), acces, who+": SETATTR with no open")
		must(t, w.cut4(h, all, 0), acces, who+": SETATTR with the other special stateid")
		for access := uint32(1); access <= 3; access++ {
			_, st = w.open4for(p.top, "f", "t", access, sized4(0))
			must(t, st, acces, who+": OPEN that empties it")
		}
		if w != p.owner { // NFSv3 can't tell truncate from ftruncate of a file opened before the chmod
			must(t, w.set(h, size(0)), acces, who+": v3 SETATTR")
			_, _, st = w.made(w.v3(8, p.top, "f", uint32(0), size(0)))
			must(t, st, acces, who+": v3 CREATE")
		}
		if a, _ := p.root.attr(h); a.Size != 7 {
			t.Fatalf("%s: it has %d bytes", who, a.Size)
		}
	}
	// Opened to write before the mode forbade it.
	must(t, p.owner.set(h, sattr(0644)), ok, "chmod")
	o, st := p.owner.open4(p.top, "f", "w", nil)
	must(t, st, ok, "open")
	must(t, p.owner.set(h, sattr(0444)), ok, "chmod")
	must(t, p.owner.cut4(h, o.id, 3), ok, "ftruncate")
	// An open that is narrowed to reading.
	st, _ = p.owner.v4(o.put(), op(21, o.id, uint32(9), uint32(1), uint32(0)))
	must(t, st, 22, "narrowed to what it wasn't opened for")
	must(t, p.owner.set(h, sattr(0644)), ok, "chmod")
	o, st = p.owner.open4for(p.top, "f", "w", 1, nil)
	must(t, st, ok, "open to read as well")
	st, r := p.owner.v4(o.put(), op(21, o.id, uint32(9), uint32(1), uint32(0)))
	must(t, st, ok, "downgrade")
	p.owner.next(r)
	p.owner.next(r, &o.id)
	must(t, p.owner.cut4(h, o.id, 0), openMode, "after a downgrade")
	st, _ = p.owner.v4(o.put(), op(21, o.id, uint32(9), uint32(3), uint32(0)))
	must(t, st, 22, "widened by a downgrade")
	// Of a file that is there, OPEN takes no other size than 0.
	must(t, p.owner.set(h, sattr(0644)), ok, "chmod")
	_, st = p.owner.open4(p.top, "f", "u", sized4(2))
	must(t, st, ok, "open")
	if a, _ := p.root.attr(h); a.Size != 3 {
		t.Fatalf("OPEN with another size: %d bytes", a.Size)
	}
}

// An open that denies others something is refused: another server couldn't be kept
// to it. The file isn't made or emptied either.
func TestShareDeny(t *testing.T) {
	p := folks(t)
	p.root.set(p.top, sattr(0777))
	h := p.file(t, p.top, "f", 0644)
	p.owner.write(h, 0, []byte("content"), 2)
	for deny := uint32(1); deny <= 3; deny++ {
		_, st := p.owner.open4deny(p.top, "f", "o", 3, deny, sized4(0))
		must(t, st, 10004, "of a file that is there")
		_, st = p.owner.open4deny(p.top, "new", "o", 3, deny, unchecked4())
		must(t, st, 10004, "of a new one")
	}
	if a, _ := p.root.attr(h); a.Size != 7 {
		t.Errorf("it has %d bytes", a.Size)
	}
	_, st := p.owner.lookup(p.top, "new")
	must(t, st, noent, "the new one")
}

// Closing a file lets go of the locks had with that open, for all servers, and
// saves what was written under them. The close can be asked again.
func TestCloseReleasesLocks(t *testing.T) {
	p := folks(t)
	p.root.set(p.top, sattr(0777))
	o, st := p.owner.open4(p.top, "f", "o", unchecked4())
	must(t, st, ok, "open")
	must(t, p.owner.set(o.h, sattr(0666)), ok, "chmod")
	other, st := p.owner.open4(p.top, "g", "o", unchecked4())
	must(t, st, ok, "open another")
	lock, st := p.owner.lock4(o, "l", true, 0, 10)
	must(t, st, ok, "lock")
	_, st = p.owner.lock4(other, "l", true, 0, 10)
	must(t, st, ok, "lock the other file")
	_, st = p.owner.write4(o, lock, 0, []byte("content"), 0)
	must(t, st, ok, "write")
	_, st = p.owner.write4(other, lock, 0, []byte("x"), 0)
	must(t, st, badState, "write with a stateid of another file")
	must(t, p.owner.cut4(other.h, o.id, 0), badState, "cut with one")
	b, st := p.group.open4(p.top, "f", "o", nil) // through the other server
	must(t, st, ok, "open")
	_, st = p.group.lock4(b, "l", true, 5, 10)
	must(t, st, denied, "lock what is locked")
	closing := func(seq uint32) uint32 {
		st, _ := p.owner.v4(o.put(), op(4, seq, o.id))
		return st
	}
	must(t, closing(7), ok, "close")
	must(t, closing(7), ok, "close, asked again")
	must(t, closing(8), badState, "another close")
	_, st = p.group.lock4(b, "l", true, 5, 10)
	must(t, st, ok, "lock after the close")
	if got := p.group.all(o.h); string(got) != "content" {
		t.Errorf("read %q", got)
	}
	g, st := p.group.open4for(p.top, "g", "o", 1, nil)
	must(t, st, ok, "open")
	_, st = p.group.lock4(g, "l", false, 0, 1)
	must(t, st, denied, "the lock on the other file")
}

// A lock made piece by piece is one.
func TestLockPieces(t *testing.T) {
	p := folks(t)
	p.root.set(p.top, sattr(0777))
	o, _ := p.owner.open4(p.top, "f", "o", unchecked4())
	must(t, p.owner.set(o.h, sattr(0666)), ok, "chmod")
	for _, r := range [][2]uint64{{50, 25}, {25, 25}, {60, 65}} {
		_, st := p.owner.lock4(o, "l", true, r[0], r[1])
		must(t, st, ok, "lock")
	}
	st, r := p.group.v4(o.put(), op(13, uint32(1), uint64(0), ^uint64(0), p.group.who, "l"))
	must(t, st, denied, "lockt")
	p.group.next(r)
	var h [2]uint32
	var off, n uint64
	p.group.get(r, &h, &off, &n)
	if off != 25 || n != 100 {
		t.Errorf("locked from %d, %d bytes", off, n)
	}
}

func TestVerify(t *testing.T) {
	p := folks(t)
	h := p.file(t, p.top, "f", 0640)
	const same, notSame, inval = 10009, 10027, 22
	mode := func(n uint32) []any { return []any{[]uint32{0, 2}, []byte(enc(n))} }
	for _, c := range []struct {
		op   uint32
		args []any
		want uint32
	}{
		{37, mode(0640), ok}, {37, mode(0600), notSame}, {17, mode(0640), same}, {17, mode(0600), ok},
		{37, []any{[]uint32{0, 1 << 22}, []byte(enc(uint32(0)))}, inval},
	} {
		st, _ := p.owner.v4(op(22, h), op(c.op, c.args...))
		must(t, st, c.want, "verify")
	}
}
