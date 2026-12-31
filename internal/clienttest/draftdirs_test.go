package clienttest

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// mkdir makes a folder, as a draft if it can.
func (h *holder) mkdir(ctx context.Context, dir uint64, name string) (uint64, error) {
	r := &meta.Make{Parent: dir, Name: name, Kind: meta.Dir, Mode: 0755}
	if i := h.DraftDir(r); i != nil {
		h.dirs.Add(1)
		return i.Ino, nil
	}
	i, err := h.Make(ctx, r)
	if err != nil {
		return 0, err
	}
	return i.Ino, nil
}

// again has a hold a folder that others looked at.
func (r *rules) again(dir uint64) {
	r.Helper()
	r.refills++
	r.fill(dir, fmt.Sprint("again", r.refills, "-"))
	r.must(r.a.saveAll(r.Context()))
}

// draftDir makes one that has to be a draft.
func (r *rules) draftDir(dir uint64, name string) uint64 {
	r.Helper()
	if !r.cut.Load() {
		r.a.Lookup(r.Context(), dir, name) // as the kernel does
	}
	i := r.a.DraftDir(&meta.Make{Parent: dir, Name: name, Kind: meta.Dir, Mode: 0755})
	if i == nil {
		r.Fatal("no draft of a folder")
	}
	return i.Ino
}

// held is a new folder that a holds, with one draft in it.
func (r *rules) held(name string) uint64 {
	r.Helper()
	d := r.mkdir(r.a.Client, name)
	r.fill(d, "w")
	r.must(r.a.saveAll(r.Context()))
	return d
}

func (r *rules) find(c *client.Client, dir uint64, path string) (*meta.Inode, error) {
	return byPath(r.Context(), c, dir, path)
}

// Folders in folders are made without a word to the cluster, and whoever asks
// for any of them finds all that is in it.
func TestHoldDirs(t *testing.T) {
	r := newRules(t)
	top := r.held("top")
	for n, c := range []*client.Client{r.s3, r.rem, r.a.Client} {
		r.again(top)
		goOn := make(chan struct{})
		r.hook(func(what string) error {
			if what == "command:make" {
				<-goOn
			}
			return nil
		})
		x := r.draftDir(top, fmt.Sprint("x", n))
		y := r.draftDir(x, "y")
		z := r.draftDir(y, "z")
		if r.a.DraftDir(&meta.Make{Parent: x, Name: "y", Kind: meta.Dir}) != nil {
			t.Error("the same name twice")
		}
		for dir, name := range map[uint64]string{x: "fx", y: "fy", z: "fz"} {
			if !r.draft(dir, name) {
				t.Fatal("no draft in a new folder")
			}
		}
		if i, err := r.find(r.a.Client, top, fmt.Sprintf("x%d/y/z/fz", n)); err != nil || i.Kind != meta.File {
			t.Error("not there for who made it:", i, err)
		}
		if i, err := r.a.Lookup(t.Context(), z, ".."); err != nil || i.Ino != y {
			t.Error("the folder above is", i, err)
		}
		if _, err := r.a.Lookup(t.Context(), z, "none"); meta.CodeOf(err) != meta.NoEntry {
			t.Error("there is something:", err)
		}
		close(goOn)
		if n == 0 { // from the inside out as well
			r.must(r.a.saveAll(t.Context()))
		}
		for _, p := range []string{"fx", "y/fy", "y/z/fz"} {
			i, err := r.find(c, top, fmt.Sprintf("x%d/%s", n, p))
			if err != nil {
				t.Error(err)
				continue
			}
			b := make([]byte, 100)
			if k, _, _ := c.ReadAt(t.Context(), i.Ino, b, 0); string(b[:k]) != "draft "+i.Name {
				t.Errorf("%s has %q", p, b[:k])
			}
		}
		if p, err := c.ReadDir(t.Context(), x, "", 100); err != nil || len(p.List) != 2 {
			t.Errorf("listed as %+v: %v", p, err)
		}
	}
	for _, p := range r.c.Check() {
		t.Error(p)
	}
}

// What is set of a new folder is so for everybody, whenever it was set.
func TestHoldDirsAttributes(t *testing.T) {
	r := newRules(t)
	top := r.held("top")
	uid, mode, less, at, later := uint32(33), uint32(0775), uint32(0500), int64(1000), int64(2000)
	for _, name := range []string{"at once", "saved between", "being saved"} {
		r.again(top)
		var asked atomic.Bool
		goOn := make(chan struct{})
		step := func() {
			switch name {
			case "saved between":
				time.Sleep(50 * time.Millisecond)
			case "being saved":
				eventually(t, "it is being saved", asked.Load)
			}
		}
		if name == "being saved" {
			r.hook(func(what string) error {
				if what == "command:make" {
					asked.Store(true)
					<-goOn
				}
				return nil
			})
		}
		d := r.draftDir(top, name)
		step()
		if i := r.a.SetSoon(d, &meta.Attrs{UID: &uid, Mode: &mode, Mtime: &at}); i == nil || i.UID != uid || i.Mode != mode || i.Mtime != at {
			t.Fatalf("not taken: %+v", i)
		}
		step()
		if !r.draft(d, "f") {
			t.Fatal("no draft")
		}
		if i, err := r.a.Inode(t.Context(), d); err != nil || i.Mtime == at || i.Mode != mode {
			t.Errorf("%s: with a file made after, it is %+v %v", name, i, err)
		}
		e := r.draftDir(d, "e")
		step()
		if r.a.SetSoon(d, &meta.Attrs{Mtime: &later}) == nil {
			t.Fatal("not taken")
		}
		if i, err := r.a.Inode(t.Context(), d); err != nil || i.Mtime != later {
			t.Errorf("%s: %+v %v", name, i, err)
		}
		close(goOn)
		if _, err := r.a.SetAttr(t.Context(), &meta.SetAttr{Ino: e, Attrs: meta.Attrs{Mode: &less}}); err != nil {
			t.Error(err)
		}
		r.must(r.a.saveAll(t.Context()))
		r.dirIs(r.s3, d, mode, later)
		if i, err := r.find(r.s3, top, name+"/e"); err != nil || i.Mode != less {
			t.Errorf("%+v %v", i, err)
		}
		if i, _ := r.find(r.s3, top, name); i == nil || i.UID != uid {
			t.Errorf("%+v", i)
		}
	}
	// A folder with setgid gives its group on.
	r.again(top)
	gid, setgid := uint32(44), uint32(02775)
	d := r.draftDir(top, "group")
	if r.a.SetSoon(d, &meta.Attrs{GID: &gid, Mode: &setgid}) == nil {
		t.Fatal("not taken")
	}
	e := r.draftDir(d, "in")
	r.draft(e, "f")
	r.must(r.a.saveAll(t.Context()))
	for _, p := range []string{"group/in", "group/in/f"} {
		if i, err := r.find(r.s3, top, p); err != nil || i.GID != gid || i.Kind == meta.Dir && i.Mode != 02755 {
			t.Errorf("%s: %+v %v", p, i, err)
		}
	}
}

// Whatever else is done with a folder that is a draft works as with any other.
func TestHoldDirsOther(t *testing.T) {
	r := newRules(t)
	ctx := t.Context()
	top := r.held("top")
	tree := func(name string) (d, e uint64) {
		r.again(top)
		d = r.draftDir(top, name)
		e = r.draftDir(d, "e")
		if !r.draft(e, "f") {
			t.Fatal("no draft")
		}
		return
	}
	d, _ := tree("rename")
	if _, err := r.a.Rename(ctx, &meta.Rename{FromParent: top, FromName: "rename", ToParent: top, ToName: "renamed"}); err != nil {
		t.Error(err)
	}
	if i, err := r.find(r.s3, top, "renamed/e/f"); err != nil {
		t.Error(i, err)
	}
	more := r.fill(d, "more")
	if i, err := r.find(r.s3, top, "renamed/"+more); err != nil {
		t.Error(i, err)
	}

	d, e := tree("remove")
	if err := r.a.Remove(ctx, top, "remove", true); meta.CodeOf(err) != meta.NotEmpty {
		t.Error("removed with something in it:", err)
	}
	r.must(r.a.Remove(ctx, e, "f", false))
	r.must(r.a.Remove(ctx, d, "e", true))
	r.must(r.a.Remove(ctx, top, "remove", true))
	if _, err := r.s3.Lookup(ctx, top, "remove"); meta.CodeOf(err) != meta.NoEntry {
		t.Error(err)
	}
	r.again(top)
	if err := r.a.Remove(ctx, r.draftDir(top, "empty"), "none", false); meta.CodeOf(err) != meta.NoEntry {
		t.Error("removing what isn't there:", err)
	}

	tree("same")
	for _, k := range []meta.Kind{meta.Dir, meta.File} {
		m := &meta.Make{Parent: top, Name: "same", Kind: k, Mode: 0755}
		if _, err := r.a.Make(ctx, m); meta.CodeOf(err) != meta.Exists {
			t.Error("made again:", err)
		}
	}
	if _, err := r.a.Make(ctx, &meta.Make{Parent: r.draftDir(r.draftDir(top, "deeper"), "links"), Name: "link", Kind: meta.Symlink, Target: "x"}); err != nil {
		t.Error(err)
	}
	if i, err := r.find(r.s3, top, "deeper/links/link"); err != nil || i.Target != "x" {
		t.Error(i, err)
	}

	// A file goes from one to another, as a draft.
	r.again(top)
	d, e = r.draftDir(top, "from"), r.draftDir(top, "to")
	ino, err := r.a.create(ctx, d, "f", []byte("moved"))
	r.must(err)
	if !r.a.RenameDraft(ino, e, "g") {
		t.Error("not renamed")
	}
	if got, err := contentOf(ctx, r.s3, e, "g"); err == nil {
		t.Error("seen before its folder is:", got)
	}
	if i, err := r.find(r.s3, top, "to/g"); err != nil || i.Size != 5 {
		t.Error(i, err)
	}
	if _, err := r.find(r.s3, top, "from/f"); meta.CodeOf(err) != meta.NoEntry {
		t.Error(err)
	}
}

// Once a folder, or a file in it, was synced, the cluster has it, and all above.
func TestHoldDirsSynced(t *testing.T) {
	r := newRules(t)
	top := r.held("top")
	for n := range 2 {
		d := r.draftDir(r.draftDir(r.draftDir(top, fmt.Sprint("x", n)), "y"), "z")
		ino, err := r.a.create(t.Context(), d, "f", []byte("synced"))
		r.must(err)
		if n == 0 {
			r.must(r.a.settle(t.Context(), ino))
		} else {
			r.must(r.a.SettleDir(t.Context(), d))
		}
		r.must(r.c.State.View(func(v *meta.View) error { // without asking anybody
			i, err := v.Inode(ino)
			for err == nil && i.Ino != top {
				if i, err = v.Inode(i.Parent); err != nil {
					t.Error("not all there is above: ", err)
				}
			}
			if err != nil {
				t.Error("not there: ", err)
			}
			return nil
		}))
	}
	for name, sync := range map[string]func(dir uint64) error{
		"synced":     func(dir uint64) error { return r.a.SettleDir(t.Context(), dir) },
		"at the end": func(uint64) error { return r.a.SettleAll(t.Context()) },
	} {
		d := r.draftDir(r.draftDir(top, name), "e") // with nothing in it
		r.must(sync(d))
		r.must(r.c.State.View(func(v *meta.View) error {
			if _, err := v.Inode(d); err != nil {
				t.Errorf("%s: not there: %v", name, err)
			}
			return nil
		}))
	}
}

// The cluster made a folder, and the answer to that was lost, so it isn't known
// to be held. Who sees the folder still finds in it all that was made.
func TestHoldDirsNoAnswer(t *testing.T) {
	r := newRules(t)
	top := r.held("top")
	for n := range 5 {
		r.again(top)
		var lost, slow atomic.Bool
		r.hook(func(what string) error {
			switch {
			case what == "after:command:make" && lost.CompareAndSwap(false, true):
				slow.Store(true)
				return errors.New("lost")
			case what == "command:make" && slow.Load() && lost.Load():
				time.Sleep(20 * time.Millisecond)
			}
			return nil
		})
		name := fmt.Sprint("x", n)
		d := r.draftDir(top, name)
		for k := range 30 {
			if !r.draft(d, fmt.Sprint("f", k)) {
				t.Fatal("no draft")
			}
		}
		e := r.draftDir(d, "e")
		r.draft(e, "deep")
		eventually(t, "the answer was lost", lost.Load)
		for k := range 30 {
			if _, err := r.find(r.s3, top, fmt.Sprintf("%s/f%d", name, 29-k)); err != nil {
				t.Fatal("the folder is there, and not all in it: ", err)
			}
		}
		if _, err := r.find(r.s3, top, name+"/e/deep"); err != nil {
			t.Error(err)
		}
		r.on.Store(nil)
		r.must(r.a.saveAll(t.Context()))
	}
	for _, p := range r.c.Check() {
		t.Error(p)
	}
}

// The active master dies while folders are being saved, and all in them gets to
// the next one. Who sees a folder there finds in it all that was made.
func TestHoldDirsNewMaster(t *testing.T) {
	r := newRules(t)
	top := r.held("top")
	was := r.c.hub.Load()
	r.hook(func(what string) error {
		if r.c.hub.Load() != was {
			if what == "command:make" { // long enough to be seen without it
				time.Sleep(20 * time.Millisecond)
			}
			return nil
		}
		if what == "command:make" || what == "after:command:make" && time.Now().UnixNano()%2 == 0 {
			for r.c.hub.Load() == was {
				time.Sleep(time.Millisecond)
			}
			return errors.New("the master died")
		}
		return nil
	})
	for n := range 20 {
		d := r.draftDir(r.draftDir(top, fmt.Sprint("x", n)), "y")
		for k := range 3 {
			if !r.draft(d, fmt.Sprint("f", k)) {
				t.Fatal("no draft")
			}
		}
	}
	time.Sleep(50 * time.Millisecond)
	r.c.NewMaster()
	for n := range 20 {
		for k := range 3 {
			if _, err := r.find(r.s3, top, fmt.Sprintf("x%d/y/f%d", 19-n, k)); err != nil {
				t.Error(err)
			}
		}
	}
	r.must(r.a.saveAll(t.Context()))
	for _, p := range r.c.Check() {
		t.Error(p)
	}
}

// Another makes a folder of the same name while this machine is cut off. Both
// are kept, with what is in them.
func TestHoldDirsConflict(t *testing.T) {
	r := newRules(t)
	top := r.held("top")
	r.cut.Store(true)
	d := r.draftDir(top, "x")
	if !r.draft(r.draftDir(d, "y"), "mine") {
		t.Fatal("no draft")
	}
	o, err := r.s3.Make(t.Context(), &meta.Make{Parent: top, Name: "x", Kind: meta.Dir, Mode: 0755})
	r.must(err)
	_, err = r.s3.Make(t.Context(), &meta.Make{Parent: o.Ino, Name: "theirs", Kind: meta.File, Mode: 0644})
	r.must(err)
	r.cut.Store(false)
	r.must(r.a.saveAll(t.Context()))
	for _, p := range []string{"x/theirs", fmt.Sprintf("x.conflict-%d/y/mine", d)} {
		if _, err := r.find(r.s3, top, p); err != nil {
			t.Error(err)
		}
	}
	if _, err := r.find(r.a.Client, top, "x/theirs"); err != nil {
		t.Error("who was cut off doesn't see the other's:", err)
	}
}

// A folder that isn't held is again after some folders were made in it.
func TestHoldDirsTakenBack(t *testing.T) {
	r := newRules(t)
	r.held("other")
	d := r.mkdir(r.s3, "d")
	n := 0
	eventually(t, "a draft of a folder", func() bool {
		n++
		name := fmt.Sprint("x", n)
		r.a.Lookup(t.Context(), d, name)
		was := r.a.dirs.Load()
		if _, err := r.a.mkdir(t.Context(), d, name); err != nil {
			t.Fatal(err)
		}
		return r.a.dirs.Load() > was
	})
	if p, err := r.s3.ReadDir(t.Context(), d, "", 1000); err != nil || len(p.List) != n {
		t.Errorf("%d made, and not that many there: %v", n, err)
	}
}
