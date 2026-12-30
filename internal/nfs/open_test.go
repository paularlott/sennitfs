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

// What an open denies, others of the same server aren't given, until it ends.
func TestShares(t *testing.T) {
	p := folks(t)
	p.root.set(p.top, sattr(0777))
	const shareDenied, locked = 10015, 10012
	o, st := p.owner.open4deny(p.top, "f", "o", 3, 2, unchecked4())
	must(t, st, ok, "open")
	must(t, p.owner.set(o.h, sattr(0666)), ok, "chmod")
	_, st = p.owner.write4(o, o.id, 0, []byte("content"), 2)
	must(t, st, ok, "write")
	try := func(what string, access, deny uint32, how raw, want uint32) *opened {
		t.Helper()
		x, st := p.root.open4deny(p.top, "f", "other", access, deny, how)
		must(t, st, want, what)
		return x
	}
	x := try("to read", 1, 0, nil, ok)
	try("to write", 2, 0, nil, shareDenied)
	try("denying reads, as one has it to read", 1, 1, nil, shareDenied)
	try("emptying it", 1, 0, sized4(0), shareDenied)
	if a, _ := p.root.attr(o.h); a.Size != 7 {
		t.Fatalf("refused, and yet it has %d bytes", a.Size)
	}
	_, st = p.root.write4(x, stateID{}, 0, []byte("x"), 0)
	must(t, st, locked, "write without an open")
	o2, st := p.owner.open4deny(p.top, "f", "o", 1, 0, nil)
	must(t, st, ok, "the same owner again")
	st, _ = p.owner.v4(o.put(), op(4, uint32(1), o2.id))
	must(t, st, ok, "close")
	try("to write, now that it is closed", 2, 0, nil, ok)
	_, st = p.owner.open4deny(p.top, "f", "o", 1, 2, nil)
	must(t, st, shareDenied, "denying what another does")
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
