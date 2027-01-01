package tree_test

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/tree"
)

func (r *rig) read(p string) string {
	r.Helper()
	i := r.at(p)
	x := r.s.Reader(r.Context(), i, 0, int64(i.Size))
	defer x.Close()
	b, err := io.ReadAll(x)
	r.must(err)
	return string(b)
}

// What takes the name between looking and removing stays.
func TestRemoveReplaced(t *testing.T) {
	r := setup(t, 1, 1)
	for _, x := range []struct {
		op   string
		kind meta.Kind
	}{{"remove", meta.File}, {"remove-tree", meta.Dir}} {
		r.make("demo/x", x.kind, "")
		was := r.at("demo/x").Ino
		replaced := false
		r.fail(func(what string) error {
			if what == "command:"+x.op {
				r.fail(nil)
				replaced = true
				r.must(r.s.Remove(r.Context(), r.at("demo").Ino, "x", x.kind == meta.Dir))
				r.make("demo/x", x.kind, "")
			}
			return nil
		})
		if _, err := tree.Remove(r.Context(), r.s, "demo/x"); err == nil || !strings.Contains(err.Error(), "replaced") {
			t.Errorf("%s: %v", x.op, err)
		}
		if now := r.at("demo/x").Ino; !replaced || now == was {
			t.Errorf("%s: it wasn't replaced", x.op)
		}
		_, err := tree.Remove(r.Context(), r.s, "demo/x")
		r.must(err)
	}
}

func TestRemove(t *testing.T) {
	r := setup(t, 2, 2)
	ctx := t.Context()
	before, err := r.s.Bucket(ctx, "demo")
	r.must(err)
	for _, d := range []string{"keep", "a", "a/b", "a/b/c", "a/many"} {
		r.make("demo/"+d, meta.Dir, "")
	}
	r.make("demo/a/b/f", meta.File, "content")
	r.make("demo/a/b/l", meta.Symlink, "f")
	two := r.make("demo/a/two", meta.File, "two names")
	_, err = r.s.Link(ctx, two.Ino, r.at("demo/keep").Ino, "two")
	r.must(err)
	for n := range 1200 {
		r.make(fmt.Sprintf("demo/a/many/%d", n), meta.File, "")
	}
	_, err = r.s.TakeSnapshot(ctx, &meta.TakeSnapshot{Bucket: "demo", Name: "s"})
	r.must(err)
	// Another client knows the folder, and holds one in it.
	o := r.c.Client("other")
	defer o.Close()
	in := r.at("demo/a/b/c")
	_, err = o.ReadDir(ctx, in.Ino, "", 10)
	r.must(err)
	open := r.at("demo/a/b/f")

	folder, err := tree.Remove(ctx, r.s, "demo/a")
	r.must(err)
	if !folder {
		t.Error("it says it was a file")
	}
	root := r.at("demo").Ino
	if _, err := r.s.Lookup(ctx, root, "a"); meta.CodeOf(err) != meta.NoEntry {
		t.Error("still there: ", err)
	}
	// Who is in it can go on until it is gone, and what they make goes too.
	_, err = o.Make(ctx, &meta.Make{Parent: in.Ino, Name: "late", Kind: meta.File})
	r.must(err)
	// The name can be used again at once.
	r.make("demo/a", meta.Dir, "")
	r.make("demo/a/new", meta.File, "new")

	steps, err := r.c.DropTrees(ctx)
	r.must(err)
	t.Log(steps, "steps")
	if _, err := r.s.Inode(ctx, in.Ino); meta.CodeOf(err) != meta.Stale {
		t.Error("a folder in it is there: ", err)
	}
	if got := r.read("demo/a/new") + r.read("demo/keep/two"); got != "newtwo names" {
		t.Errorf("what is left has %q", got)
	}
	x := r.s.Reader(ctx, open, 0, 7)
	if b, err := io.ReadAll(x); err != nil || string(b) != "content" {
		t.Errorf("a file that was open: %q, %v", b, err)
	}
	x.Close()
	after, err := r.s.Bucket(ctx, "demo")
	r.must(err)
	if n := after.Files - before.Files; n != 4 { // keep, keep/two, a, a/new
		t.Errorf("%d files and folders are counted", n)
	}
	snap, err := r.s.Path(ctx, "demo", after.SnapshotFolder()+"/s/a/b/f")
	r.must(err)
	x = r.s.Reader(ctx, snap, 0, 7)
	if b, err := io.ReadAll(x); err != nil || string(b) != "content" {
		t.Errorf("in the snapshot: %q, %v", b, err)
	}
	x.Close()

	// A file, and what can't be removed.
	if folder, err := tree.Remove(ctx, r.s, "demo/a/new"); err != nil || folder {
		t.Error("a file: ", folder, err)
	}
	for _, p := range []string{"demo", "demo/", "demo/none", "demo/none/x", "demo/keep/two/x", "other/x", "demo/" + after.SnapshotFolder(), "demo/" + after.SnapshotFolder() + "/s", "demo/" + after.SnapshotFolder() + "/s/a"} {
		if _, err := tree.Remove(ctx, r.s, p); err == nil {
			t.Errorf("%s was removed", p)
		}
	}
	// A bucket can be deleted before all of it is gone.
	_, err = r.s.CreateBucket(ctx, &meta.CreateBucket{Name: "gone", Copies: 2})
	r.must(err)
	r.make("gone/d", meta.Dir, "")
	r.make("gone/d/f", meta.File, "x")
	_, err = tree.Remove(ctx, r.s, "gone/d")
	r.must(err)
	r.must(r.s.DeleteBucket(ctx, "gone"))
	_, err = r.c.DropTrees(ctx)
	r.must(err)
}

// A clone of a folder that is removed right after has all, and so has the one
// that is removed while it is still being copied.
func TestRemoveClones(t *testing.T) {
	r := setup(t, 2, 2)
	r.make("demo/a", meta.Dir, "")
	r.make("demo/a/sub", meta.Dir, "")
	for n := range 700 {
		r.make(fmt.Sprintf("demo/a/sub/%d", n), meta.File, "")
	}
	r.make("demo/a/sub/f", meta.File, "content")
	r.cp("demo/a", "demo/b", tree.Options{})
	r.cp("demo/a", "demo/c", tree.Options{})
	for _, p := range []string{"demo/a", "demo/c"} {
		_, err := tree.Remove(t.Context(), r.s, p)
		r.must(err)
	}
	_, err := r.c.DropTrees(t.Context())
	r.must(err)
	if got := r.read("demo/b/sub/f"); got != "content" {
		t.Errorf("%q", got)
	}
	if l, err := r.s.ReadDir(t.Context(), r.at("demo/b/sub").Ino, "", 2000); err != nil || len(l.List) != 701 {
		t.Errorf("%d files are left, %v", len(l.List), err)
	}
}

// Buckets with chunks of different sizes can be cloned to each other.
func TestChunkSizes(t *testing.T) {
	r := setup(t, 2, 2)
	for name, size := range map[string]uint32{"small": 64 << 10, "large": 1 << 20} {
		_, err := r.s.CreateBucket(t.Context(), &meta.CreateBucket{Name: name, Copies: 2, ChunkSize: size})
		r.must(err)
	}
	big := strings.Repeat("0123456789abcdef", 3<<20/16) + "end"
	for _, x := range [][2]string{{"small", "large"}, {"large", "small"}} {
		from, to := x[0]+"/d", x[1]+"/copy"
		r.make(from, meta.Dir, "")
		for name, s := range map[string]string{"none": "", "one": "1", "big": big} {
			r.make(from+"/"+name, meta.File, s)
		}
		// In small steps, which are kept as layers.
		i := r.at(from + "/big")
		r.write(i.Ino, "changed")
		want := "changed" + big[7:]
		r.cp(from, to, tree.Options{})
		if r.read(to+"/big") != want || r.read(to+"/one") != "1" || r.read(to+"/none") != "" {
			t.Errorf("from %s to %s the content differs", from, to)
		}
		if cs, err := r.s.FileChunk(t.Context(), r.at(to+"/big")); err != nil || cs != map[string]int{"small": 64 << 10, "large": 1 << 20}[x[1]] {
			t.Errorf("the copy has chunks of %d, %v", cs, err)
		}
		again, err := tree.Copy(t.Context(), r.s, from, to, tree.Options{})
		r.must(err)
		if again.Files != 0 || again.Same != 3 {
			t.Errorf("the second time: %+v", again)
		}
	}
}
