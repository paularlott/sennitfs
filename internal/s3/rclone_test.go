package s3

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// The real rclone, configured by its environment only.
func TestRclone(t *testing.T) {
	bin, err := exec.LookPath("rclone")
	if err != nil {
		if bin = "/opt/homebrew/bin/rclone"; exec.Command(bin, "version").Run() != nil {
			t.Skip("rclone isn't installed")
		}
	}
	t.Parallel()
	g := newRig(t, 1<<20)
	a := g.user(meta.User{Name: "root", Admin: true})
	w := g.user(meta.User{Name: "writer", Grants: []meta.Grant{{Bucket: "files", Write: true}}})
	home := t.TempDir()
	run := func(u *user, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append(args, "--retries=1", "--low-level-retries=2")...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "RCLONE_CONFIG=" + filepath.Join(home, "none.conf"),
			"RCLONE_CONFIG_T_TYPE=s3", "RCLONE_CONFIG_T_PROVIDER=Other", "RCLONE_CONFIG_T_ENDPOINT=" + g.http.URL,
			"RCLONE_CONFIG_T_ACCESS_KEY_ID=" + u.key, "RCLONE_CONFIG_T_SECRET_ACCESS_KEY=" + u.secret,
			"RCLONE_CONFIG_T_REGION=us-east-1", "RCLONE_CONFIG_T_FORCE_PATH_STYLE=true"}
		out, err := cmd.CombinedOutput()
		var lines []string
		for l := range strings.Lines(string(out)) {
			if !strings.Contains(l, "NOTICE: Config file") { // there is none, as intended
				lines = append(lines, l)
			}
		}
		return strings.Join(lines, ""), err
	}
	must := func(u *user, args ...string) string {
		t.Helper()
		out, err := run(u, args...)
		if err != nil {
			t.Fatalf("rclone %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}

	src, back := t.TempDir(), t.TempDir()
	write := func(name string, data []byte, mode os.FileMode, at time.Time) {
		p := filepath.Join(src, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, mode)
		os.Chtimes(p, at, at)
	}
	at := time.Unix(1600000000, 123456000)
	for n := range 60 {
		write(fmt.Sprintf("dir%d/sub/file %d+ä.txt", n%5, n), random(n*n*20), 0o640, at.Add(time.Duration(n)*time.Hour))
	}
	write("empty", nil, 0o644, at)
	big := random(60<<20 + 12345)
	write("big", big, 0o600, at)

	must(a, "mkdir", "t:files")
	if out := must(w, "lsd", "t:"); !strings.Contains(out, "files") {
		t.Errorf("lsd: %q", out)
	}
	if out, err := run(w, "mkdir", "t:nope"); err == nil {
		t.Errorf("a user who isn't an admin made a bucket: %s", out)
	}
	// Parts of 5 MiB, the least rclone allows, are whole chunks and get shared.
	// Those of 5 MiB + 1 KiB below aren't, and are stored again.
	small := []string{"--s3-upload-cutoff=8M", "--s3-chunk-size=5M", "--metadata"}
	must(w, append([]string{"copy", src, "t:files/a"}, small...)...)
	if out := must(w, "check", "--download", src, "t:files/a"); !strings.Contains(out, "0 differences") {
		t.Errorf("check: %s", out)
	}
	must(w, "check", src, "t:files/a")
	must(w, "copy", filepath.Join(src, "big"), "t:files/odd", "--s3-upload-cutoff=8M", "--s3-chunk-size=5121K")
	if i, err := g.c.Path(t.Context(), "files", "a/big"); err != nil || i.Mode != 0o600 || i.Mtime != at.UnixNano() || !strings.HasSuffix(i.ETag, "-13") || i.UID != uint32(os.Getuid()) {
		t.Errorf("%+v %v", i, err)
	}

	// A second time there is nothing to do.
	if out := must(w, "copy", "-v", src, "t:files/a", "--metadata"); strings.Contains(out, "Copied") || strings.Contains(out, "Updated") {
		t.Errorf("copied again: %s", out)
	}

	// Copies within the server, whole and in parts.
	must(w, "copy", "t:files/a", "t:files/b", "--metadata")
	must(w, "copyto", "t:files/a/big", "t:files/inparts", "--s3-copy-cutoff=10M", "--s3-chunk-size=5M")
	must(w, "check", "t:files/a", "t:files/b", "--download")

	// Sync: one changed, one touched, one new, some gone.
	write("dir0/sub/file 5+ä.txt", []byte("changed"), 0o644, at.Add(99*time.Hour))
	os.Chtimes(filepath.Join(src, "dir1/sub/file 1+ä.txt"), at, at)
	write("new/one", []byte("new"), 0o644, at)
	os.RemoveAll(filepath.Join(src, "dir2"))
	out := must(w, append([]string{"sync", "-v", src, "t:files/a"}, small...)...)
	if n := strings.Count(out, ": Deleted"); n != 12 {
		t.Errorf("%d deleted: %s", n, out)
	}
	must(w, "check", "--download", src, "t:files/a")
	if out := must(w, "lsf", "-R", "--files-only", "t:files/a"); strings.Count(out, "\n") != 51 {
		t.Errorf("lsf: %s", out)
	}
	if out := must(w, "lsf", "t:files/a"); strings.Contains(out, "dir2") || !strings.Contains(out, "new/") {
		t.Errorf("lsf: %s", out)
	}

	// And back, large ones in several ranges at once.
	must(w, "sync", "t:files/a", back, "--metadata", "--multi-thread-cutoff=10M", "--multi-thread-streams=4")
	must(w, "check", src, back)
	fi, err := os.Stat(filepath.Join(back, "big"))
	if err != nil || fi.Mode().Perm() != 0o600 || !fi.ModTime().Equal(at) {
		t.Errorf("%v %v", fi, err)
	}
	for _, k := range []string{"odd/big", "inparts"} {
		p := filepath.Join(back, "x")
		must(w, "copyto", "t:files/"+k, p)
		if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, big) {
			t.Errorf("%s came back different: %d bytes, %v", k, len(b), err)
		}
	}

	// Old versions, as rclone sees them.
	must(a, "mkdir", "t:versions")
	if out := must(a, "backend", "versioning", "t:versions", "Enabled"); !strings.Contains(out, "Enabled") {
		t.Errorf("versioning: %s", out)
	}
	for _, text := range []string{"first", "second", "third"} {
		write("v", []byte(text), 0o644, time.Now())
		must(a, "copyto", filepath.Join(src, "v"), "t:versions/d/v")
	}
	must(a, "deletefile", "t:versions/d/v")
	if out := must(a, "lsf", "-R", "--files-only", "t:versions"); out != "" {
		t.Errorf("listed although deleted: %q", out)
	}
	old := strings.Fields(must(a, "lsf", "-R", "--files-only", "--s3-versions", "t:versions"))
	if len(old) != 3 {
		t.Errorf("old versions: %q", old)
	}
	texts := map[string]bool{}
	for _, v := range old {
		texts[must(a, "cat", "--s3-versions", "t:versions/"+v)] = true
	}
	if len(texts) != 3 || !texts["first"] || !texts["second"] || !texts["third"] {
		t.Errorf("their content: %v", texts)
	}
	must(a, "backend", "cleanup-hidden", "t:versions")
	must(a, "rmdir", "t:versions")

	must(w, "deletefile", "t:files/inparts")
	must(w, "delete", "t:files/b")
	must(w, "purge", "t:files/a")
	if out := must(w, "lsf", "-R", "t:files"); len(strings.Fields(out)) != 2 || !strings.Contains(out, "odd/big\n") {
		t.Errorf("left: %q", out)
	}
	must(a, "purge", "t:files")
	if out := must(a, "lsd", "t:"); out != "" {
		t.Errorf("buckets left: %q", out)
	}
	g.nothingBuilding(0)
}
