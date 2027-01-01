package clienttest

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// The time that a folder is shown to have after something was made or removed in it
// stays when that is saved, as rsync looks at it once and sets it if it is wrong.
// The clocks of the master and the mount may differ.
func TestHoldFolderTimeStays(t *testing.T) {
	big := strings.Repeat("0123456789abcde", 40*4096/15)
	for _, x := range []struct {
		what string
		do   func(r *rules, d uint64)
	}{
		{"a file made", func(r *rules, d uint64) { r.fill(d, "new") }},
		{"many files made", func(r *rules, d uint64) {
			for n := range 20 {
				r.fill(d, fmt.Sprint("many", n))
			}
		}},
		{"a file replaced", func(r *rules, d uint64) { r.replaced(d, "small", "new") }},
		{"a file replaced by a large one", func(r *rules, d uint64) { r.replaced(d, "large", big) }},
		{"a folder made", func(r *rules, d uint64) { r.draftDir(d, "sub") }},
		{"a file removed", func(r *rules, d uint64) {
			r.a.Lookup(r.Context(), d, "small")
			if !r.a.RemoveSoon(r.Context(), d, "small", false) {
				r.Fatal("not removed here")
			}
		}},
		{"a file made in a new folder", nil},
		{"a time in the future set, and a file made", func(r *rules, d uint64) {
			later := time.Now().Add(time.Hour).UnixNano()
			if r.a.SetSoon(d, &meta.Attrs{Mtime: &later}) == nil {
				r.Fatal("not set here")
			}
			r.must(r.a.SettleAll(r.Context()))
			r.fill(d, "after")
		}},
	} {
		for _, ahead := range []time.Duration{0, time.Minute, -time.Minute} {
			t.Run(fmt.Sprintf("%s, master ahead %v", x.what, ahead), func(t *testing.T) {
				r := newRules(t)
				r.c.Now = func() time.Time { return time.Now().Add(ahead) }
				d := r.held("d")
				for _, name := range []string{"small", "large"} {
					i, err := r.s3.Make(t.Context(), &meta.Make{Parent: d, Name: name, Kind: meta.File, Mode: 0644})
					r.must(err)
					_, err = r.s3.WriteAt(t.Context(), i.Ino, []client.Span{{Data: []byte("old")}}, 1)
					r.must(err)
				}
				r.again(d)
				r.names(r.a.Client, d)
				before, err := r.a.Inode(t.Context(), d)
				r.must(err)
				if x.do != nil {
					x.do(r, d)
				} else {
					d = r.draftDir(d, "sub")
					r.fill(d, "in")
				}
				i, err := r.a.Inode(t.Context(), d)
				r.must(err)
				shown := i.Mtime
				if shown <= before.Mtime && x.do != nil && !strings.Contains(x.what, "future") || shown > time.Now().Add(2*time.Minute).UnixNano() {
					t.Errorf("shown %d after %d", shown, before.Mtime)
				}
				r.must(r.a.saveAll(t.Context()))
				r.must(r.a.SettleAll(t.Context()))
				for who, c := range map[string]*client.Client{"here": r.a.Client, "a mount": r.rem, "another": r.s3} {
					if i, err := c.Inode(t.Context(), d); err != nil || i.Mtime != shown {
						t.Errorf("%s it has moved by %v: %v", who, time.Duration(i.Mtime-shown), err)
					}
				}
			})
		}
	}
}

// Each change gives a folder a later time than it was shown to have, whatever the
// clocks say and in whichever order the changes are saved. A time that somebody
// set stays until something changes.
func TestHoldFolderTimeGoesOn(t *testing.T) {
	for _, ahead := range []time.Duration{0, time.Minute, -time.Minute} {
		t.Run(fmt.Sprint("master ahead ", ahead), func(t *testing.T) {
			r := newRules(t)
			var now atomic.Int64
			now.Store(int64(ahead))
			r.c.Now = func() time.Time { return time.Now().Add(time.Duration(now.Load())) }
			d, name := r.saved("d")
			at := func(c *client.Client) int64 {
				t.Helper()
				i, err := c.Inode(t.Context(), d)
				r.must(err)
				return i.Mtime
			}
			last := at(r.a.Client)
			later := func(what string, by *client.Client) {
				t.Helper()
				if x := at(by); x <= last {
					t.Errorf("%s: %v after the time before", what, time.Duration(x-last))
				} else {
					last = x
				}
			}
			stays := func(what string) {
				t.Helper()
				for who, c := range map[string]*client.Client{"here": r.a.Client, "a mount": r.rem, "another": r.s3} {
					if x := at(c); x != last {
						t.Errorf("%s: %s it has moved by %v", what, who, time.Duration(x-last))
					}
				}
			}
			r.again(d)
			r.names(r.a.Client, d)
			last = at(r.a.Client)
			var made []uint64
			for n := range 5 {
				name := fmt.Sprint("new", n)
				r.fill(d, name)
				later("made", r.a.Client)
			}
			r.a.mu.Lock()
			for ino := range r.a.files {
				made = append(made, ino)
			}
			r.a.mu.Unlock()
			if !r.a.RemoveSoon(t.Context(), d, name, false) {
				t.Fatal("not removed here")
			}
			later("removed", r.a.Client)
			// The newest first.
			slices.Sort(made)
			slices.Reverse(made)
			for _, ino := range made {
				r.must(r.a.settle(t.Context(), ino))
				if x := at(r.a.Client); x != last {
					t.Errorf("one was saved, and it has moved by %v", time.Duration(x-last))
				}
			}
			r.must(r.a.SettleAll(t.Context()))
			stays("saved")

			// Others and this mount take turns.
			for n := range 3 {
				for _, who := range []string{"s3", "mount"} {
					c := r.s3
					if who == "mount" {
						c = r.a.Client
						r.again(d)
						r.names(c, d)
						r.fill(d, fmt.Sprint("turn", n))
					} else if _, err := c.Make(t.Context(), &meta.Make{Parent: d, Name: fmt.Sprint("s3-", n), Kind: meta.File, Mode: 0644}); err != nil {
						t.Fatal(err)
					}
					later(who, c)
					r.must(r.a.saveAll(t.Context()))
					// Mounts are told of it, but nobody waits for them.
					eventually(t, "the time of what "+who+" did", func() bool { return at(r.a.Client) == last && at(r.rem) == last })
					stays(who)
				}
			}

			// The clocks change, as if this machine's were set back.
			now.Add(int64(time.Minute))
			r.again(d)
			r.names(r.a.Client, d)
			later("the clock was set back", r.a.Client)
			r.fill(d, "back")
			later("made after that", r.a.Client)
			r.must(r.a.saveAll(t.Context()))
			stays("saved after that")

			r.again(d)
			r.names(r.a.Client, d)
			r.fill(d, "before")
			past := int64(1000)
			if r.a.SetSoon(d, &meta.Attrs{Mtime: &past}) == nil {
				t.Fatal("not set here")
			}
			last = past
			r.must(r.a.saveAll(t.Context()))
			r.must(r.a.SettleAll(t.Context()))
			stays("set")
		})
	}
}
