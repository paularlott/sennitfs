package clienttest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// replaced is a file in a held folder that a draft took the place of, here only.
func (r *rules) replaced(dir uint64, name, content string) (ino uint64) {
	r.Helper()
	tmp := "." + name + ".tmp"
	r.a.Lookup(r.Context(), dir, tmp)
	r.a.Lookup(r.Context(), dir, name)
	if !r.draft(dir, tmp) {
		r.Fatal("no draft")
	}
	i, err := r.a.Lookup(r.Context(), dir, tmp)
	r.must(err)
	f := r.a.files[i.Ino]
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data = []byte(content)
	if !r.a.RenameDraft(i.Ino, dir, name) {
		r.Fatal("not renamed as a draft")
	}
	return i.Ino
}

// has checks what a client finds at a name.
func (r *rules) has(c *client.Client, dir uint64, name, want string) {
	r.Helper()
	i, err := c.Lookup(r.Context(), dir, name)
	if err != nil {
		r.Errorf("%s: %v", name, err)
		return
	}
	b := make([]byte, len(want)+10)
	n, _, _ := c.ReadAt(r.Context(), i.Ino, b, 0)
	if string(b[:n]) != want || i.Size != uint64(len(want)) {
		r.Errorf("%s has %d bytes, %.30q, not %d, %.30q", name, i.Size, b[:n], len(want), want)
	}
}

func (r *rules) names(c *client.Client, dir uint64) string {
	r.Helper()
	p, err := c.ReadDir(r.Context(), dir, "", 1000)
	r.must(err)
	var l []string
	for _, i := range p.List {
		if !strings.HasPrefix(i.Name, "w") && !strings.HasPrefix(i.Name, "again") {
			l = append(l, i.Name)
		}
	}
	return strings.Join(l, " ")
}

// A file is replaced without a word to the cluster, and whoever asks for it
// finds the new one, once.
func TestHoldReplacing(t *testing.T) {
	r := newRules(t)
	big := strings.Repeat("0123456789abcde", 40*4096/15)
	clients := []*client.Client{r.a.Client, r.rem, r.s3}
	files, size := 0, 0
	for n, first := range clients {
		d := r.mkdir(r.s3, fmt.Sprint("d", n))
		names := []string{"small", "large"}
		old := map[string]uint64{}
		for _, name := range names {
			i, err := r.s3.Make(t.Context(), &meta.Make{Parent: d, Name: name, Kind: meta.File, Mode: 0644})
			r.must(err)
			_, err = r.s3.WriteAt(t.Context(), i.Ino, []client.Span{{Data: []byte("old " + name)}}, 1)
			r.must(err)
			old[name] = i.Ino
			for _, c := range clients {
				r.has(c, d, name, "old "+name)
			}
		}
		r.again(d)
		r.names(r.a.Client, d) // it knows all of them
		r.hook(func(what string) error {
			if strings.HasPrefix(what, "command:") && what != "command:inos" {
				t.Error("asked for", what)
			}
			return nil
		})
		small, large := r.replaced(d, "small", "new"), r.replaced(d, "large", big)
		for name, ino := range map[string]uint64{"small": small, "large": large} {
			if i, err := r.a.Lookup(t.Context(), d, name); err != nil || i.Ino != ino {
				t.Error("not seen here:", i, err)
			}
		}
		r.on.Store(nil)
		if first == r.a.Client { // only its user has the content until then
			r.must(r.a.saveAll(t.Context()))
		}
		for _, c := range append([]*client.Client{first}, clients...) {
			r.has(c, d, "small", "new")
			r.has(c, d, "large", big)
			if got := r.names(c, d); got != "large small" {
				t.Error("there are", got)
			}
		}
		for name, ino := range old {
			if i, err := r.s3.Inode(t.Context(), ino); err == nil && i.Unlinked == 0 {
				t.Error("still a file: the old", name)
			}
		}
		p, err := r.s3.ReadDir(t.Context(), d, "", 1000)
		r.must(err)
		files++ // the folder
		for _, i := range p.List {
			files, size = files+1, size+int(i.Size)
		}
	}
	b, err := r.s3.Bucket(t.Context(), "demo")
	r.must(err)
	if int(b.Files) != files || int(b.Bytes) != size {
		t.Errorf("counted %d files and %d bytes, there are %d and %d", b.Files, b.Bytes, files, size)
	}
}

// Until the new one is saved completely the old one is there as it was, should
// this machine go away. What it saves later isn't lost.
func TestHoldReplacingCutOff(t *testing.T) {
	big := strings.Repeat("0123456789abcde", 40*4096/15)
	for _, at := range []string{"command:make", "command:patch", "command:rename", "after:command:rename"} {
		for _, other := range []bool{false, true} { // another replaces it as well meanwhile
			t.Run(fmt.Sprint(at, " ", other), func(t *testing.T) {
				r := newRules(t)
				d := r.held("d")
				if !r.draft(d, "x") {
					t.Fatal("no draft")
				}
				r.must(r.a.saveAll(t.Context()))
				want := "new"
				if at != "command:make" {
					want = big
				}
				ino := r.replaced(d, "x", want)
				reached := false
				r.hook(func(what string) error {
					if what == at && !reached {
						reached = true
						r.cut.Store(true)
						return errors.New("cut off")
					}
					return nil
				})
				done := make(chan error, 1)
				go func() { done <- r.a.saveAll(t.Context()) }()
				eventually(t, "it to be cut off", r.cut.Load)
				r.on.Store(nil)
				now := "draft x"
				if at == "after:command:rename" {
					now = want
				}
				eventually(t, "the lease to end", func() bool {
					i, err := r.s3.Lookup(t.Context(), d, "x")
					return err == nil && i != nil
				})
				r.has(r.s3, d, "x", now)
				if other {
					i, err := r.s3.Make(t.Context(), &meta.Make{Parent: d, Name: "o", Kind: meta.File, Mode: 0644})
					r.must(err)
					_, err = r.s3.WriteAt(t.Context(), i.Ino, []client.Span{{Data: []byte("theirs")}}, 1)
					r.must(err)
					_, err = r.s3.Rename(t.Context(), &meta.Rename{FromParent: d, FromName: "o", ToParent: d, ToName: "x"})
					r.must(err)
				}
				r.cut.Store(false)
				<-done
				eventually(t, "it to be saved", func() bool { r.a.saveAll(t.Context()); return !r.a.IsDraft(ino) })
				left := "x"
				if other {
					r.has(r.s3, d, "x", "theirs")
					if at != "after:command:rename" {
						kept := fmt.Sprint("x.conflict-", ino)
						r.has(r.s3, d, kept, want)
						left += " " + kept
					}
				} else {
					r.has(r.s3, d, "x", want)
				}
				if got := r.names(r.s3, d); got != left {
					t.Errorf("there are %q, not %q", got, left)
				}
			})
		}
	}
}

// An answer that is lost, and another master, change nothing about that.
func TestHoldReplacingNoAnswer(t *testing.T) {
	for _, at := range []string{"command:make", "after:command:make", "new master"} {
		t.Run(at, func(t *testing.T) {
			r := newRules(t)
			d := r.held("d")
			if !r.draft(d, "x") {
				t.Fatal("no draft")
			}
			r.must(r.a.saveAll(t.Context()))
			ino := r.replaced(d, "x", "new")
			from := time.Now()
			if at == "new master" {
				r.c.NewMaster()
			} else {
				r.hook(func(what string) error {
					if what == at && time.Since(from) < 300*time.Millisecond {
						return errors.New("lost")
					}
					return nil
				})
			}
			f := r.a.files[ino]
			r.a.saveAll(t.Context())
			f.mu.Lock()
			if !f.done {
				f.data = []byte("newer")
			}
			want := string(f.data)
			f.mu.Unlock()
			r.has(r.s3, d, "x", want)
			if got := r.names(r.s3, d); got != "x" {
				t.Error("there are", got)
			}
		})
	}
}

// Tried once without an answer, it is saved in steps: the old one isn't gone
// before the last.
func TestHoldReplacingAgain(t *testing.T) {
	r := newRules(t)
	d := r.held("d")
	if !r.draft(d, "x") {
		t.Fatal("no draft")
	}
	r.must(r.a.saveAll(t.Context()))
	ino := r.replaced(d, "x", "new")
	r.hook(func(what string) error {
		if what == "command:make" {
			return errors.New("lost")
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if r.a.saveAll(ctx) == nil {
		t.Fatal("saved")
	}
	r.hook(func(what string) error {
		if what == "command:patch" {
			r.cut.Store(true)
			return errors.New("cut off")
		}
		return nil
	})
	go r.a.saveAll(t.Context())
	eventually(t, "it to be cut off", r.cut.Load)
	r.on.Store(nil)
	r.has(r.s3, d, "x", "draft x")
	r.cut.Store(false)
	eventually(t, "it to be saved", func() bool { r.a.saveAll(t.Context()); return !r.a.IsDraft(ino) })
	r.has(r.s3, d, "x", "new")
	if got := r.names(r.s3, d); got != "x" {
		t.Error("there are", got)
	}
}

// Removing the new one doesn't bring the old one back, and neither does renaming
// it. A folder isn't replaced.
func TestHoldReplacingRemoved(t *testing.T) {
	r := newRules(t)
	d := r.held("d")
	for _, n := range []string{"x", "y"} {
		if !r.draft(d, n) {
			t.Fatal("no draft")
		}
	}
	r.must(r.a.saveAll(t.Context()))
	if x := r.replaced(d, "x", "new"); r.a.DropDraft(x) {
		t.Error("dropped as if there was none")
	}
	r.must(r.a.Remove(t.Context(), d, "x", false))
	r.a.Lookup(t.Context(), d, "z")
	y := r.replaced(d, "y", "new")
	if r.a.RenameDraft(y, d, "z") {
		t.Error("renamed as if there was none")
	}
	r.must(r.a.rename(t.Context(), y, d, "y", "z"))
	for _, c := range []*client.Client{r.a.Client, r.s3} {
		if got := r.names(c, d); got != "z" {
			t.Error("there are", got)
		}
	}
	r.has(r.s3, d, "z", "new")
	r.again(d)
	_, err := r.a.Make(t.Context(), &meta.Make{Parent: d, Name: "sub", Kind: meta.Dir, Mode: 0755})
	r.must(err)
	r.again(d)
	r.a.Lookup(t.Context(), d, "sub")
	r.a.Lookup(t.Context(), d, "f")
	if !r.draft(d, "f") {
		t.Fatal("no draft")
	}
	i, err := r.a.Lookup(t.Context(), d, "f")
	r.must(err)
	if r.a.RenameDraft(i.Ino, d, "sub") {
		t.Error("a folder was replaced")
	}
}

// Who goes through folders holds the next ones before the first file, and not
// any more once another wants one of them.
func TestHoldRun(t *testing.T) {
	r := newRules(t)
	var dirs []uint64
	for n := range 8 {
		d := r.mkdir(r.s3, fmt.Sprint("d", n))
		for f := range 3 {
			_, err := r.s3.Make(t.Context(), &meta.Make{Parent: d, Name: fmt.Sprint("f", f), Kind: meta.File, Mode: 0644})
			r.must(err)
		}
		dirs = append(dirs, d)
	}
	if r.a.HoldNow(t.Context(), dirs[0]) {
		t.Error("held the first one at once")
	}
	for _, d := range dirs[:4] {
		r.again(d)
	}
	for _, d := range dirs[4:6] {
		if !r.a.HoldNow(t.Context(), d) {
			t.Fatal("not held")
		}
		if !r.draft(d, "new") {
			t.Error("not all is known of it")
		}
		r.replaced(d, "f1", "new")
		if r.a.HoldNow(t.Context(), d) {
			t.Error("held twice")
		}
	}
	r.seen(r.s3, dirs[5], "new")
	r.has(r.s3, dirs[5], "f1", "new")
	if r.a.HoldNow(t.Context(), dirs[6]) {
		t.Error("held although others are there too")
	}
	r.has(r.s3, dirs[4], "f1", "new")
}
