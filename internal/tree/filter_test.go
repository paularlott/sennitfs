package tree

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestExclude(t *testing.T) {
	for _, x := range []struct{ pattern, out, in string }{ // folders end in /
		{".git", ".git .git/ a/.git a/b/.git/", ".gitignore x.git git"},
		{"cache/", "cache/ a/cache/", "cache a/cache caches/"},
		{"/cache", "cache cache/", "a/cache"},
		{"/a/cache/", "a/cache/", "a/cache b/a/cache/ cache/"},
		{"a/cache", "a/cache b/a/cache", "xa/cache cache"},
		{"*.log", "x.log a/.log a/b/c.log/", "x.log.1 log"},
		{"/*.log", "x.log", "a/x.log"},
		{"/a/*", "a/b a/c/ a/c/d", "a/ b/a/c"},
		{"/a/**", "a/b a/c/d", "a/ b/a/c"},
		{"**/x", "x a/x a/b/x", "ax"},
		{"/**/x", "a/x a/b/x", "x"},
		{"a**z", "az a/b/z q/a1/z", "bz"},
		{"file?", "file1 a/file2", "file file10"},
		{"[a-c]1", "a1 q/c1", "d1 -1"},
		{"[!a-c]1", "d1", "a1"},
		{"[]x]", "] x", "y"},
		{"a.b", "a.b", "axb"},
		{`\*x`, `\*x`, "ax"},
		{`\*x*`, "*x *xy", "ax"},
		{"é?", "éa éb", "é e"},
		{"/tmp/***", "tmp/ tmp/x", "tmp a/tmp/"},
		{"tmp/***", "tmp/ a/tmp/", "tmp"},
	} {
		var f Filter
		if x.pattern == `\*x` {
			x.out, x.in = "*x", `\*x ax`
		}
		if err := f.Exclude(x.pattern); err != nil {
			t.Error(err)
			continue
		}
		for _, l := range []struct {
			paths string
			out   bool
		}{{x.out, true}, {x.in, false}} {
			for p := range strings.FieldsSeq(l.paths) {
				name, dir := strings.CutSuffix(p, "/")
				// Out isn't asked about what is in a folder that is left out.
				out := f.Out(name, dir)
				for d := filepath.Dir(name); d != "."; d = filepath.Dir(d) {
					out = out || f.Out(d, true)
				}
				if out != l.out {
					t.Errorf("%q leaves out %q: %v", x.pattern, p, out)
				}
			}
		}
	}
	for _, p := range []string{"", "/", "a***", "/***", "[a", `*\`, "[a\\"} {
		if err := new(Filter).Exclude(p); err == nil {
			t.Errorf("%q is taken", p)
		}
	}
	var f Filter
	if err := f.Lines("# a comment\n\n.git\r\n- *.log\n"); err != nil || len(f) != 2 || !f.Out("x.log", false) || !f.Out(".git", true) {
		t.Error("lines:", f, err)
	}
	if err := f.Lines("+ x\n"); err == nil {
		t.Error("includes are taken")
	}
}

// The same is left out as by rsync itself, where rsync 3 is installed. But for
// letters such as é, which for rsync are two characters.
func TestLikeRsync(t *testing.T) {
	if v, _ := exec.Command("rsync", "--version").Output(); !strings.HasPrefix(string(v), "rsync  version 3") {
		t.Skip("no rsync 3")
	}
	src, dst := t.TempDir(), t.TempDir()
	names := []string{"a", "b", "ab", "a.b", "*", "a-b", "[a]", `a\b`}
	var all []string
	var fill func(d string, depth int)
	fill = func(d string, depth int) {
		for _, n := range names {
			p := filepath.Join(d, n)
			if depth < 2 && len(n) != 3 {
				if err := os.Mkdir(filepath.Join(src, p), 0755); err != nil {
					t.Fatal(err)
				}
				all = append(all, p+"/")
				fill(p, depth+1)
			} else {
				if err := os.WriteFile(filepath.Join(src, p), nil, 0644); err != nil {
					t.Fatal(err)
				}
				all = append(all, p)
			}
		}
	}
	fill("", 0)
	parts := []string{"a", "b", "ab", ".", "*", "**", "?", "/", "/", "[ab]", "[!a]", "[^b]", "[a-b]", `\*`, `\`, "-", "/***", "[]a]", `[\]a]`, "[[:alpha:]]"}
	var tried atomic.Int32
	var wg sync.WaitGroup
	slots := make(chan struct{}, 6)
	for n := range 400 {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			r := rand.New(rand.NewPCG(1, uint64(n)))
			var pattern string
			for range 1 + r.IntN(4) {
				pattern += parts[r.IntN(len(parts))]
			}
			var f Filter
			if strings.Contains(pattern, `\/`) || pattern == "**/***" || f.Exclude(pattern) != nil { // of no use, and other than there
				return
			}
			tried.Add(1)
			o, err := exec.Command("rsync", "-rn", "--out-format=%n", "--exclude="+pattern, src+"/", dst+"/").CombinedOutput()
			if err != nil {
				t.Error(err, string(o))
				return
			}
			var theirs, ours []string
			for l := range strings.Lines(string(o)) {
				if l = strings.TrimSuffix(l, "\n"); l != "./" {
					theirs = append(theirs, l)
				}
			}
			for i := 0; i < len(all); i++ {
				name, dir := strings.CutSuffix(all[i], "/")
				if !f.Out(name, dir) {
					ours = append(ours, all[i])
					continue
				}
				for top := all[i]; dir && i+1 < len(all) && strings.HasPrefix(all[i+1], top); {
					i++
				}
			}
			slices.Sort(theirs)
			slices.Sort(ours)
			if !slices.Equal(theirs, ours) {
				var diff []string
				for _, p := range all {
					if slices.Contains(theirs, p) != slices.Contains(ours, p) {
						diff = append(diff, fmt.Sprintf("%s(rsync copies: %v)", p, slices.Contains(theirs, p)))
					}
				}
				t.Errorf("%q: %v", pattern, diff[:min(len(diff), 4)])
			}
		})
	}
	wg.Wait()
	t.Log(tried.Load(), "patterns")
}
