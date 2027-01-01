package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/nfs"
	"github.com/paularlott/sennitfs/internal/tree"
)

var cloneCommand = &cli.Command{
	Name:  "clone",
	Usage: "Copy a folder within the cluster without copying the data",
	Description: "Copies everything in FROM to TO. TO is created if it doesn't exist. The new files share the stored chunks of the originals, but changing one doesn't change the other. Owner, group, mode and time are kept, unless you set another owner or group with --chown.\n\n" +
		"On Linux, you can give two folders in the same SennitFS mount. This needs no key, and works with the same permissions as cp and rm: files you can't read are skipped, and the copies belong to you.\n\n" +
		"You can also give both as BUCKET:PATH. demo:code is the folder code in the bucket demo, and demo: is the whole bucket. This needs a key for the cluster, and file permissions are not checked. Anything else is a path on this machine. If such a path has a colon in its first name, put ./ in front of it.\n\n" +
		"Files with the same size and time are skipped, so you can run an interrupted copy again.",
	Arguments: []cli.Argument{arg("from", "the folder to copy"), arg("to", "the folder to copy its content to")},
	Flags: []cli.Flag{
		&cli.StringSliceFlag{Name: "exclude", Usage: "skip files and folders that match this pattern, as in rsync: a name, *.log, cache/ for folders only, or /top for one directly in FROM. Can be given several times"},
		&cli.StringSliceFlag{Name: "exclude-from", Usage: "file with one --exclude pattern per line"},
		&cli.StringFlag{Name: "chown", Usage: "set this owner and group on all copied files: 33:33, www-data:www-data, 33 for only the owner or :33 for only the group. On a mount, only root can give files to other users"},
		&cli.BoolFlag{Name: "delete", Usage: "delete files in TO that aren't in FROM, except excluded ones"},
		&cli.BoolFlag{Name: "all", Usage: "also copy files with the same size and time"},
		&cli.BoolFlag{Name: "dry-run", Aliases: []string{"n"}, Usage: "show what would be done, without doing it"},
		&cli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "show each file and folder"},
	},
	Run: clone,
}

func clone(ctx context.Context, cmd *cli.Command) error {
	o := nfs.CloneOptions{Exclude: cmd.GetStringSlice("exclude"), Delete: cmd.GetBool("delete"), All: cmd.GetBool("all"), DryRun: cmd.GetBool("dry-run")}
	for _, f := range cmd.GetStringSlice("exclude-from") {
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("--exclude-from: %w", err)
		}
		l, err := tree.Patterns(string(b))
		if err != nil {
			return fmt.Errorf("--exclude-from %s: %w", f, err)
		}
		o.Exclude = append(o.Exclude, l...)
	}
	var leave tree.Filter
	for _, p := range o.Exclude {
		if err := leave.Exclude(p); err != nil {
			return err
		}
	}
	var err error
	if o.UID, o.GID, err = owners(cmd.GetString("chown")); err != nil {
		return err
	}
	if o.DryRun || cmd.GetBool("verbose") {
		o.Say = func(what, path string) { fmt.Printf("%-6s %s\n", what, path) }
	}
	said := 0
	o.Failed = func(path, why string) {
		if said++; said <= 20 || o.Say != nil {
			fmt.Fprintf(os.Stderr, "not done: %s: %s\n", path, why)
		} else if said == 21 {
			fmt.Fprintln(os.Stderr, "and more: --verbose shows all")
		}
	}
	began := time.Now()
	var r *tree.Result
	from, to := cmd.GetStringArg("from"), cmd.GetStringArg("to")
	_, _, a := inBucket(from)
	_, _, b := inBucket(to)
	if a != b && from != "" && to != "" {
		return errors.New("give both as BUCKET:PATH, or both as folders in one mount")
	}
	src, err := stored(from)
	if err != nil {
		return err
	}
	dst, err := stored(to)
	if err != nil {
		return err
	}
	if !a {
		r, err = nfs.Clone(ctx, from, to, o)
	} else {
		err = ask(func(ctx context.Context, _ *cli.Command, c *client.Client, _ *tabwriter.Writer) (err error) {
			r, err = tree.Copy(ctx, c, src, dst, tree.Options{Exclude: leave, UID: o.UID, GID: o.GID, Delete: o.Delete, All: o.All, DryRun: o.DryRun, Say: o.Say, Failed: o.Failed})
			return err
		})(ctx, cmd)
	}
	if r == nil {
		return err
	}
	would := ""
	if o.DryRun {
		would = "would have "
	}
	if r.Whole && err == nil && r.Failed == 0 {
		fmt.Printf("copied the whole folder in %.2f s\n", time.Since(began).Seconds())
		return nil
	}
	fmt.Printf("%scopied %s files (%s), %s folders and %s links in %.1f s\n", would, humanize.Comma(int64(r.Files)),
		humanize.IBytes(r.Bytes), humanize.Comma(int64(r.Folders)), humanize.Comma(int64(r.Links)), time.Since(began).Seconds())
	for _, x := range []struct {
		n    int
		what string
	}{{r.Same, "already up to date"}, {r.Changed, "only changed in owner, mode or time"}, {r.Deleted, "deleted"}, {r.Gone, "deleted from the source during the copy"}} {
		if x.n > 0 {
			fmt.Printf("%s %s\n", humanize.Comma(int64(x.n)), x.what)
		}
	}
	if err != nil {
		return fmt.Errorf("the copy is not complete, run it again to continue: %w", err)
	}
	if r.Failed > 0 {
		return fmt.Errorf("%s could not be copied or deleted", humanize.Comma(int64(r.Failed)))
	}
	return nil
}

// owners reads USER:GROUP, either of which can be left out. They are numbers,
// or names on this machine.
func owners(s string) (uid, gid *uint32, err error) {
	number := func(s string, find func(string) (string, error)) (*uint32, error) {
		if s == "" {
			return nil, nil
		}
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			id, e := find(s)
			if e != nil {
				return nil, fmt.Errorf("--chown: %w", e)
			}
			if n, err = strconv.ParseUint(id, 10, 32); err != nil {
				return nil, fmt.Errorf("--chown: %w", err)
			}
		}
		v := uint32(n)
		return &v, nil
	}
	u, g, _ := strings.Cut(s, ":")
	uid, err = number(u, func(s string) (string, error) {
		x, err := user.Lookup(s)
		if err != nil {
			return "", err
		}
		return x.Uid, nil
	})
	gid, err2 := number(g, func(s string) (string, error) {
		x, err := user.LookupGroup(s)
		if err != nil {
			return "", err
		}
		return x.Gid, nil
	})
	return uid, gid, errors.Join(err, err2)
}

// bucketRef is what can be before the colon, as in knot.
var bucketRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{1,61}[A-Za-z0-9]$`)

// inBucket splits bucket:path, by how it is written alone. Two colons are
// taken as one.
func inBucket(p string) (bucket, path string, ok bool) {
	bucket, path, ok = strings.Cut(p, ":")
	if !ok || !bucketRef.MatchString(bucket) {
		return "", "", false
	}
	return bucket, strings.Trim(strings.TrimPrefix(path, ":"), "/"), true
}

// explicit is stored for commands that go to the cluster of the configuration. They
// don't take a path in a mount: the mount can be of another cluster, and a link on
// the way could lead to something else than what was meant.
func explicit(p string) (string, error) {
	if _, _, ok := inBucket(p); !ok {
		return "", fmt.Errorf("%q isn't BUCKET:PATH, like demo:code. This command doesn't take paths on this machine", p)
	}
	return stored(p)
}

// stored returns the bucket and path, with a / between, for what was given to
// a command. One on this machine has to be under a mount.
func stored(p string) (string, error) {
	if p == "" {
		return "", errors.New("a path is empty")
	}
	if bucket, path, ok := inBucket(p); ok {
		if path == "" {
			return bucket, nil
		}
		for name := range strings.SplitSeq(path, "/") {
			if name == "" || name == "." || name == ".." {
				return "", fmt.Errorf("%s: a path in a bucket can't have empty, . or .. names", p)
			}
		}
		return bucket + "/" + path, nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	// The end of it may not be there yet, and the rest can have links.
	for at, rest := abs, ""; ; at, rest = filepath.Dir(at), filepath.Join(filepath.Base(at), rest) {
		if real, err := filepath.EvalSymlinks(at); err == nil {
			abs = filepath.Join(real, rest)
			break
		} else if !errors.Is(err, os.ErrNotExist) || at == "/" {
			return "", err
		}
	}
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", fmt.Errorf("%s: paths on this machine work on Linux only. For a path in a bucket, use BUCKET:PATH, like demo:code", p)
	}
	s, ok := mounted(string(info), abs)
	if !ok {
		return "", fmt.Errorf("%s isn't under a SennitFS mount. For a path in a bucket, use BUCKET:PATH, like demo:code", p)
	}
	return s, nil
}

// mounted finds what a path is in the storage, from /proc/self/mountinfo.
func mounted(info, path string) (string, bool) {
	best, found := "", ""
	for l := range strings.Lines(info) {
		// 36 35 98:0 /root /at options [optional]... - type source options
		f := strings.Fields(l)
		dash := 6
		for dash < len(f) && f[dash] != "-" {
			dash++
		}
		if dash+2 >= len(f) {
			continue
		}
		at := nfs.Unescape(f[4])
		rest, ok := strings.CutPrefix(path+"/", strings.TrimSuffix(at, "/")+"/")
		if !ok || len(at) < len(best) {
			continue
		}
		best, found = at, "" // of several at one place the last is on top
		if src, ok := strings.CutPrefix(nfs.Unescape(f[dash+2]), "sennit:/"); ok && f[dash+1] == "fuse.sennit" {
			found = strings.Trim(filepath.Join("/", src, nfs.Unescape(f[3]), rest), "/")
			if found == "" {
				found = "/"
			}
		}
	}
	return found, found != ""
}
