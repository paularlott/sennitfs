package nfs

import (
	"bytes"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/meta"
)

// people are the callers of these tests: 1 owns things, 2 is in their group
// (100), 3 is nobody to them, and 0 is root.
type people struct {
	*site
	root, owner, group, other *wire
	top                       []byte
}

func folks(t *testing.T) *people {
	x := setup(t)
	p := &people{site: x, root: dial(t, x.s[0], 0, 0), owner: dial(t, x.s[0], 1, 100), group: dial(t, x.s[1], 2, 2, 100), other: dial(t, x.s[1], 3, 3)}
	p.top = p.root.mount("/files")
	for n, w := range []*wire{p.root, p.owner, p.group, p.other} {
		w.register(fmt.Sprint("p", n))
	}
	return p
}

func (p *people) file(t *testing.T, dir []byte, name string, mode uint32) []byte {
	t.Helper()
	h, _, st := p.owner.create(dir, name, mode)
	must(t, st, ok, "create "+name)
	return h
}

// sets for SETATTR
func setOwner(uid uint32) raw { return enc(false, true, uid, false, false, uint32(0), uint32(0)) }
func setGroup(gid uint32) raw { return enc(false, false, true, gid, false, uint32(0), uint32(0)) }

var (
	touchNow = raw(enc(false, false, false, false, uint32(1), uint32(1)))
	touchAt  = raw(enc(false, false, false, false, uint32(2), uint32(5), uint32(0), uint32(2), uint32(5), uint32(0)))
	atimeAt  = raw(enc(false, false, false, false, uint32(2), uint32(5), uint32(0), uint32(0)))
)

func (w *wire) set(h []byte, set raw) uint32 {
	w.t.Helper()
	st, _ := w.v3(2, h, set, false)
	return st
}

// set4 is the same with NFSv4's SETATTR.
func (w *wire) set4(h []byte, mask []uint32, vals raw) uint32 {
	w.t.Helper()
	st, _ := w.v4(op(22, h), op(34, stateID{}, mask, []byte(vals)))
	return st
}

func TestSetAttrPermission(t *testing.T) {
	p := folks(t)
	h := p.file(t, p.top, "f", 0664)
	for _, c := range []struct {
		what string
		who  *wire
		set  raw
		want uint32
	}{
		{"chmod by the group", p.group, sattr(0777), perm},
		{"chmod by another", p.other, sattr(0777), perm},
		{"chmod by the owner", p.owner, sattr(0664), ok},
		{"chmod by root", p.root, sattr(0664), ok},
		{"chown by the owner", p.owner, setOwner(2), perm},
		{"chown by the owner to itself", p.owner, setOwner(1), ok},
		{"chown by another to itself", p.other, setOwner(3), perm},
		{"chgrp by the owner to a group it isn't in", p.owner, setGroup(5), perm},
		{"chgrp by the owner to its own", p.owner, setGroup(100), ok},
		{"chgrp by the group", p.group, setGroup(2), perm},
		{"touch by the group, which may write", p.group, touchNow, ok},
		{"touch by another", p.other, touchNow, acces},
		{"a time set by the group", p.group, touchAt, perm},
		{"a time set by another", p.other, touchAt, perm},
		{"the time of access set by another", p.other, atimeAt, perm},
		{"a time set by the owner", p.owner, touchAt, ok},
		{"truncate by the group", p.group, size(5), ok},
		{"truncate by another", p.other, size(0), acces},
		{"chown by root", p.root, setOwner(9), ok},
	} {
		must(t, c.who.set(h, c.set), c.want, c.what)
	}
	// NFSv4 has the same rules.
	h = p.file(t, p.top, "g", 0664)
	must(t, p.other.set4(h, []uint32{0, 2}, enc(uint32(0777))), perm, "v4 chmod")
	must(t, p.owner.set4(h, []uint32{0, 1 << 4}, enc("2")), perm, "v4 chown")
	must(t, p.owner.set4(h, []uint32{0, 1 << 5}, enc("5")), perm, "v4 chgrp")
	must(t, p.group.set4(h, []uint32{0, 1 << 22}, enc(uint32(0))), ok, "v4 touch")
	must(t, p.group.set4(h, []uint32{0, 1 << 22}, enc(uint32(1), int64(5), uint32(0))), perm, "v4 time")
	must(t, p.other.set4(h, []uint32{1 << 4}, enc(uint64(0))), acces, "v4 truncate")
	if a, _ := p.root.attr(h); a.Mode != 0664 || a.UID != 1 || a.GID != 100 || a.Size != 0 {
		t.Fatalf("%+v", a)
	}
}

func (p *people) mode(t *testing.T, h []byte, want uint32, what string) {
	t.Helper()
	if a, _ := p.root.attr(h); a == nil || a.Mode != want {
		t.Fatalf("%s: %+v, want mode %o", what, a, want)
	}
}

func TestSetIDBits(t *testing.T) {
	p := folks(t)
	h := p.file(t, p.top, "f", 0775)
	p.owner.set(h, sattr(06775))
	p.mode(t, h, 06775, "set by the owner")
	_, st := p.group.write(h, 0, []byte("x"), 0)
	must(t, st, ok, "write")
	p.mode(t, h, 0775, "written by the group")

	// Set while the data of a write that came before waits: it stays.
	p.owner.write(h, 0, []byte("y"), 0)
	must(t, p.owner.set(h, sattr(04775)), ok, "chmod")
	p.owner.commit(h)
	p.mode(t, h, 04775, "chmod after an unsaved write")
	// Set through another server meanwhile: saving takes it away.
	p.owner.set(h, sattr(0775))
	p.owner.write(h, 0, []byte("z"), 0)
	must(t, dial(t, p.s[1], 0, 0).set(h, sattr(04775)), ok, "chmod")
	p.owner.commit(h)
	p.mode(t, h, 0775, "saved after a chmod elsewhere")

	p.owner.set(h, sattr(06775))
	must(t, p.group.set(h, size(3)), ok, "truncate")
	p.mode(t, h, 0775, "cut by the group")
	p.owner.set(h, sattr(06775))
	p.root.write(h, 0, []byte("x"), 2)
	p.mode(t, h, 06775, "written by root")
	p.root.set(h, setOwner(1))
	p.mode(t, h, 0775, "chown")

	p.root.set(h, setGroup(7)) // the owner isn't in that
	must(t, p.owner.set(h, sattr(02775)), ok, "chmod")
	p.mode(t, h, 0775, "setgid for a group the owner isn't in")
	must(t, p.owner.set(h, sattr(04755)), ok, "chmod")
	p.mode(t, h, 04755, "setuid")

	// In a setgid folder of another group.
	d, _, _ := p.root.mkdir(p.top, "d", 0777)
	p.root.set(d, setGroup(7))
	p.root.set(d, sattr(02777))
	f, a, st := p.owner.create(d, "f", 02755)
	must(t, st, ok, "create")
	if a.GID != 7 || a.Mode != 0755 {
		t.Fatalf("%+v", a)
	}
	_ = f
}

func TestFolderPermission(t *testing.T) {
	p := folks(t)
	d, _, st := p.owner.mkdir(p.top, "d", 0750)
	must(t, st, ok, "mkdir")
	f := p.file(t, d, "f", 0666)
	sub, _, _ := p.owner.mkdir(d, "sub", 0777)
	open, _, _ := p.other.mkdir(p.top, "open", 0777)
	link := func(w *wire, dir []byte, name string) uint32 {
		st, _ := w.v3(10, dir, name, sattr(0777), "to")
		return st
	}
	st3 := func(w *wire, proc uint32, args ...any) uint32 { st, _ := w.v3(proc, args...); return st }
	list := func(w *wire, dir []byte) uint32 { return st3(w, 16, dir, uint64(0), uint64(0), uint32(4096)) }
	plus := func(w *wire, dir []byte) uint32 {
		return st3(w, 17, dir, uint64(0), uint64(0), uint32(4096), uint32(4096))
	}
	find := func(w *wire, dir []byte, name string) uint32 { _, st := w.lookup(dir, name); return st }
	create := func(w *wire, dir []byte, name string) uint32 { _, _, st := w.create(dir, name, 0644); return st }
	excl := func(w *wire, dir []byte, name string) uint32 { _, _, st := w.exclusive(dir, name, 5); return st }
	mkdir := func(w *wire, dir []byte, name string) uint32 { _, _, st := w.mkdir(dir, name, 0755); return st }

	// The group may look but not change, another may nothing.
	must(t, find(p.group, d, "f"), ok, "lookup by the group")
	must(t, list(p.group, d), ok, "readdir by the group")
	must(t, find(p.other, d, "f"), acces, "lookup by another")
	must(t, find(p.other, d, "none"), acces, "lookup by another of what isn't there")
	must(t, find(p.other, d, ".."), acces, "lookup of ..")
	must(t, list(p.other, d), acces, "readdir by another")
	must(t, plus(p.other, d), acces, "readdirplus by another")
	st, _ = p.other.v4(op(22, d), op(15, "f"))
	must(t, st, acces, "v4 lookup")
	st, _ = p.other.v4(op(22, d), op(26, uint64(0), uint64(0), uint32(4096), uint32(4096), []uint32{}))
	must(t, st, acces, "v4 readdir")
	st, _ = p.other.v4(op(22, sub), op(16), op(15, "f"))
	must(t, st, acces, "v4 lookup after lookupp")
	for _, w := range []*wire{p.group, p.other} {
		must(t, create(w, d, "new"), acces, "create")
		must(t, excl(w, d, "new"), acces, "exclusive create")
		must(t, mkdir(w, d, "new"), acces, "mkdir")
		must(t, link(w, d, "new"), acces, "symlink")
		must(t, st3(w, 12, d, "f"), acces, "remove")
		must(t, st3(w, 13, d, "sub"), acces, "rmdir")
		must(t, st3(w, 14, d, "f", d, "g"), acces, "rename")
		must(t, st3(w, 14, d, "f", open, "g"), acces, "rename out")
		must(t, create(w, open, "mine"), ok, "create in an open folder")
		must(t, st3(w, 14, open, "mine", d, "mine"), acces, "rename in")
		_, st = w.open4(d, "new", "o", unchecked4())
		must(t, st, acces, "v4 create")
		_, st = w.open4(d, "new", "o", exclusive4(3))
		must(t, st, acces, "v4 exclusive create")
		st, _ = w.v4(op(22, d), op(28, "f"))
		must(t, st, acces, "v4 remove")
		st, _ = w.v4(op(22, d), op(32), op(22, open), op(29, "f", "g"))
		must(t, st, acces, "v4 rename")
		st, _ = w.v4(op(22, d), op(6, uint32(2), "new", []uint32{0, 2}, enc(uint32(0711))))
		must(t, st, acces, "v4 mkdir")
	}
	must(t, mkdir(p.group, d, "sub"), exist, "mkdir of what is there")
	must(t, excl(p.group, d, "f"), exist, "exclusive create of what is there")
	must(t, find(p.root, d, "f"), ok, "lookup by root")
	must(t, create(p.root, d, "root's"), ok, "create by root")
	must(t, st3(p.owner, 12, d, "root's"), ok, "root's file removed by the folder's owner")

	// Write without execute isn't enough, nor execute without read to list.
	p.owner.set(d, sattr(0721))
	must(t, create(p.group, d, "new"), acces, "create without execute")
	must(t, find(p.other, d, "f"), ok, "lookup with execute")
	must(t, list(p.other, d), acces, "readdir with execute only")
	p.owner.set(d, sattr(0730))
	must(t, create(p.group, d, "new"), ok, "create with write and execute")
	must(t, st3(p.group, 12, d, "f"), ok, "remove of another's file")
	_, st = p.root.attr(f)
	must(t, st, stale, "removed")

	// A folder that moves to another has to be writable, as its ".." changes.
	mine, _, _ := p.root.mkdir(open, "root's", 0755)
	must(t, st3(p.other, 14, open, "root's", sub, "x"), acces, "a folder moved to another")
	must(t, st3(p.other, 14, open, "root's", open, "x"), ok, "renamed in its own")
	_ = mine
}

func TestStickyFolder(t *testing.T) {
	p := folks(t)
	d, _, _ := p.root.mkdir(p.top, "tmp", 01777)
	p.file(t, d, "f", 0666)
	st3 := func(w *wire, proc uint32, args ...any) uint32 { st, _ := w.v3(proc, args...); return st }
	_, _, st := p.other.create(d, "g", 0644)
	must(t, st, ok, "create")
	must(t, st3(p.other, 12, d, "f"), perm, "remove of another's")
	must(t, st3(p.other, 14, d, "f", d, "h"), perm, "rename of another's")
	must(t, st3(p.other, 14, d, "g", d, "f"), perm, "rename over another's")
	st, _ = p.other.v4(op(22, d), op(28, "f"))
	must(t, st, perm, "v4 remove")
	must(t, st3(p.other, 12, d, "none"), noent, "remove of what isn't there")
	must(t, st3(p.other, 14, d, "g", d, "h"), ok, "rename of its own")
	must(t, st3(p.owner, 12, d, "f"), ok, "remove of its own")
	must(t, st3(p.root, 12, d, "h"), ok, "remove by root")
	e, _, _ := p.owner.mkdir(p.top, "mine", 01777)
	p.other.create(e, "x", 0644)
	must(t, st3(p.owner, 12, e, "x"), ok, "remove by the folder's owner")
}

func TestReadAndWritePermission(t *testing.T) {
	p := folks(t)
	h := p.file(t, p.top, "f", 0640)
	_, st := p.owner.write(h, 0, []byte("text"), 2)
	must(t, st, ok, "write")
	read := func(w *wire) uint32 { _, _, _, st := w.read(h, 0, 10); return st }
	write := func(w *wire) uint32 { _, st := w.write(h, 0, []byte("t"), 0); return st }
	open := func(w *wire, access uint32) uint32 { _, st := w.open4for(p.top, "f", "o", access, nil); return st }
	openCreate := func(w *wire, access uint32) uint32 {
		_, st := w.open4for(p.top, "f", "o", access, unchecked4())
		return st
	}
	v3create := func(w *wire, set raw) uint32 { st, _ := w.v3(8, p.top, "f", uint32(0), set); return st }
	for _, c := range []struct {
		mode                     uint32
		who                      *wire
		read, write              uint32 // READ and WRITE
		open, openRW             uint32 // OPEN in v4, to read, and to write
		create3, create3Truncate uint32
	}{
		{0640, p.owner, ok, ok, ok, ok, ok, ok},
		{0640, p.group, ok, acces, ok, acces, ok, acces},
		{0640, p.other, acces, acces, acces, acces, acces, acces},
		{0640, p.root, ok, ok, ok, ok, ok, ok},
		{0620, p.group, acces, ok, acces, ok, ok, ok},
		{0604, p.group, acces, acces, acces, acces, acces, acces}, // the group's bits count, not the others'
		{0711, p.other, ok, acces, ok, acces, ok, acces},          // what can be run can be read
		{0444, p.owner, ok, ok, ok, acces, ok, ok},                // it may have it open
		{0000, p.owner, ok, ok, acces, acces, ok, ok},
		{0000, p.root, ok, ok, ok, ok, ok, ok},
	} {
		must(t, p.owner.set(h, sattr(c.mode)), ok, "chmod")
		what := fmt.Sprintf("%o by %s: ", c.mode, map[*wire]string{p.root: "root", p.owner: "owner", p.group: "group", p.other: "other"}[c.who])
		must(t, read(c.who), c.read, what+"READ")
		must(t, write(c.who), c.write, what+"WRITE")
		must(t, open(c.who, 1), c.open, what+"OPEN to read")
		must(t, open(c.who, 2), c.openRW, what+"OPEN to write")
		must(t, openCreate(c.who, 2), c.openRW, what+"OPEN with create, to write")
		must(t, v3create(c.who, sattr(0644)), c.create3, what+"v3 CREATE")
		must(t, v3create(c.who, size(4)), c.create3Truncate, what+"v3 CREATE with a size")
	}
	// A right given counts at once, and so does one taken away, but through
	// another server only within 2 s while writes go on.
	p.owner.set(h, sattr(0660))
	must(t, write(p.group), ok, "write")
	must(t, dial(t, p.s[1], 1, 100).set(h, sattr(0640)), ok, "chmod")
	time.Sleep(saveAfter + 50*time.Millisecond)
	must(t, write(p.group), acces, "write after a chmod on the other server")
	must(t, write(p.owner), ok, "write")
	must(t, dial(t, p.s[0], 1, 100).set(h, sattr(0660)), ok, "chmod")
	must(t, write(p.group), ok, "write, the right given on the other server")
	must(t, p.owner.set(h, sattr(0640)), ok, "chmod")
	must(t, dial(t, p.s[1], 1, 100).set(h, sattr(0640)), ok, "chmod")
	must(t, write(p.group), acces, "write after a chmod on its server")
	must(t, p.owner.set(h, sattr(0660)), ok, "chmod")
	must(t, write(p.group), ok, "write after a chmod")
}

// TestReadOnlyCreate: open(O_CREAT|O_WRONLY, 0444), then writing.
func TestReadOnlyCreate(t *testing.T) {
	p := folks(t)
	h := p.file(t, p.top, "v3", 0444)
	_, st := p.owner.write(h, 0, []byte("abc"), 2)
	must(t, st, ok, "write")
	o, st := p.owner.open4(p.top, "v4", "o", enc(uint32(0), []uint32{0, 2}, []byte(enc(uint32(0444)))))
	must(t, st, ok, "open")
	_, st = p.owner.write4(o, o.id, 0, []byte("abc"), 0)
	must(t, st, ok, "write")
	_, st = p.owner.commit(o.h)
	must(t, st, ok, "commit")
	o, st = p.owner.open4(p.top, "v4x", "o", exclusive4(1))
	must(t, st, ok, "open")
	must(t, p.owner.set4(o.h, []uint32{0, 2}, enc(uint32(0444))), ok, "setattr")
	_, st = p.owner.write4(o, o.id, 0, []byte("abc"), 2)
	must(t, st, ok, "write")
	_, st = p.owner.open4for(p.top, "v4x", "o2", 2, nil)
	must(t, st, acces, "opening it again to write")
	if got := p.other.all(o.h); string(got) != "abc" {
		t.Fatalf("read %q", got)
	}
}

// TestGivingAway: only root says whom a new file belongs to.
func TestGivingAway(t *testing.T) {
	p := folks(t)
	set := raw(enc(true, uint32(0644), true, uint32(0), true, uint32(0), false, uint32(0), uint32(0)))
	_, a, st := p.owner.made(p.owner.v3(8, p.top, "f", uint32(0), set))
	must(t, st, ok, "create")
	if a.UID != 1 || a.GID != 100 {
		t.Fatalf("%+v", a)
	}
	set = raw(enc(true, uint32(0755), true, uint32(8), true, uint32(9), false, uint32(0), uint32(0)))
	_, a, st = p.root.made(p.root.v3(9, p.top, "d", set))
	must(t, st, ok, "mkdir")
	if a.UID != 8 || a.GID != 9 {
		t.Fatalf("%+v", a)
	}
}

func TestRootSquash(t *testing.T) {
	x := setupWith(t, Options{RootSquash: true, DefaultUID: 99, DefaultGID: 98}, 5*time.Second)
	root, one := dial(t, x.s[0], 0, 0), dial(t, x.s[1], 1, 0, 0, 5)
	top := root.mount("/files")
	h, a, st := root.create(top, "f", 0600)
	must(t, st, ok, "create")
	if a.UID != 99 || a.GID != 98 {
		t.Fatalf("%+v", a)
	}
	g, a, st := one.create(top, "g", 0600)
	must(t, st, ok, "create")
	if a.UID != 1 || a.GID != 98 {
		t.Fatalf("%+v", a)
	}
	_, _, _, st = root.read(g, 0, 10)
	must(t, st, acces, "read of a user's file")
	must(t, root.set(h, setOwner(1)), perm, "chown")
	st, r := root.v3(4, g, uint32(63))
	must(t, st, ok, "access")
	root.post(r)
	var may uint32
	if root.get(r, &may); may != 0 {
		t.Fatalf("access %#x", may)
	}
	o := Options{RootSquash: true, DefaultUID: 99, DefaultGID: 98}
	if c := o.caller(&gonfs.Cred{Known: true, UID: 1, GID: 2, GIDs: []uint32{0, 5}}); c.GIDs[0] != 98 || c.GIDs[1] != 5 {
		t.Fatalf("%+v", c)
	}
}

// TestLostAnswers: something is made, but the answer doesn't come. The second
// try mustn't find the name taken.
func TestLostAnswers(t *testing.T) {
	x := setupWith(t, Options{}, 100*time.Millisecond)
	w := dial(t, x.s[0], 1, 1)
	w.register("w")
	top := w.mount("/files")
	var until atomic.Int64
	lose := func() {
		until.Store(time.Now().Add(130 * time.Millisecond).UnixNano()) // longer than the client's patience
		x.failing(func(what string) error {
			if what == "after:command:make" && time.Now().UnixNano() < until.Load() {
				return errTest
			}
			return nil
		})
	}
	lose()
	_, _, st := w.mkdir(top, "d", 0755)
	must(t, st, ok, "mkdir")
	lose()
	st, _ = w.v3(10, top, "l", sattr(0777), "to")
	must(t, st, ok, "symlink")
	lose()
	st, _ = w.v3(8, top, "g", uint32(1), sattr(0644))
	must(t, st, ok, "guarded create")
	lose()
	_, st = w.open4(top, "o", "o", guarded4())
	must(t, st, ok, "guarded open")
	x.failing(nil)
	_, _, st = w.mkdir(top, "d", 0755)
	must(t, st, exist, "mkdir again")
	st, _ = w.v3(8, top, "g", uint32(1), sattr(0644))
	must(t, st, exist, "guarded create again")
}

// TestSessionLostInUnlock: the server learns of the loss from an unlock, which
// holds up nothing that telling NFSv4's clients needs.
func TestSessionLostInUnlock(t *testing.T) {
	x := setup(t)
	a := dial(t, x.s[0], 1, 1)
	a.register("a")
	root := a.mount("/files")
	for n, last := range []func(o *opened, id stateID) raw{
		func(o *opened, id stateID) raw {
			return bytes.Join([][]byte{o.put(), op(14, uint32(2), uint32(1), id, uint64(0), uint64(100))}, nil)
		},
		func(o *opened, id stateID) raw {
			return bytes.Join([][]byte{o.put(), op(13, uint32(2), uint64(0), uint64(1), a.who, "q")}, nil)
		},
	} {
		o, st := a.open4(root, fmt.Sprint(n), "o", unchecked4())
		must(t, st, ok, "open")
		id, st := a.lock4(o, "p", true, 0, 100)
		must(t, st, ok, "lock")
		x.cluster.State.View(func(v *meta.View) error {
			for _, s := range v.Sessions() {
				if strings.HasPrefix(s.Gateway, "nfs0") {
					go x.cluster.Command(t.Context(), meta.NewCommand("session-end", &meta.EndSession{ID: s.ID}))
				}
			}
			return nil
		})
		time.Sleep(50 * time.Millisecond)
		body := enc("", uint32(0), uint32(2))
		if _, err := a.call(100003, 4, 1, append(body, last(o, id)...)); err != nil {
			t.Fatal(err)
		}
		_, st = a.commit(o.h) // still serving
		must(t, st, ok, "commit")
		a.create(root, "any", 0644)
		a.register(fmt.Sprint("again", n))
	}
}

// TestLockRights: a lock needs no open the server knows of, so whether the
// caller may use the file at all has to be looked at.
func TestLockRights(t *testing.T) {
	p := folks(t)
	h := p.file(t, p.top, "f", 0640)
	lock := func(w *wire) uint32 {
		id, st := w.lock4(&opened{h: h}, "l", true, 0, 10) // under no open
		if st == ok {
			body := enc("", uint32(0), uint32(2))
			w.call(100003, 4, 1, append(body, bytes.Join([][]byte{op(22, h), op(14, uint32(2), uint32(1), id, uint64(0), uint64(10))}, nil)...))
		}
		return st
	}
	test := func(w *wire) uint32 {
		st, _ := w.v4(op(22, h), op(13, uint32(2), uint64(0), uint64(10), w.who, "l"))
		return st
	}
	for _, c := range []struct {
		mode uint32
		who  *wire
		name string
		want uint32
	}{
		{0640, p.owner, "owner", ok},
		{0640, p.group, "group", ok},
		{0640, p.other, "other", acces},
		{0640, p.root, "root", ok},
		{0620, p.group, "group", ok},
		{0604, p.group, "group", acces},
		{0000, p.owner, "owner", ok}, // it may have it open
	} {
		must(t, p.owner.set(h, sattr(c.mode)), ok, "chmod")
		what := fmt.Sprintf("%o by %s: ", c.mode, c.name)
		must(t, lock(c.who), c.want, what+"LOCK")
		must(t, test(c.who), c.want, what+"LOCKT")
	}
	// Nor under an open of another file.
	o, st := p.other.open4(p.top, "own", "o", unchecked4())
	if st == ok {
		must(t, p.owner.set(h, sattr(0640)), ok, "chmod")
		_, st = p.other.lock4(&opened{id: o.id, h: h}, "l", true, 0, 10)
		must(t, st, acces, "LOCK under another file's open")
	}
}
