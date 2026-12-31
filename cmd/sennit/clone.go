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
	Usage: "Copy a folder within the storage, without its content being read or sent",
	Description: "What is in FROM is then in TO, which is made if it isn't there. The new files share the stored chunks of the old ones, and changing one doesn't change the other. They keep their uid, gid, mode and time. --chown forces another owner or group on all of the copy.\n\n" +
		"On Linux, for two folders under one SennitFS mount, the mount does it, and nothing else is needed. Everybody can do with it what they could with cp and rm: files they may not read are left out, and the copies belong to them.\n\n" +
		"demo:code is the folder code in the bucket demo, and demo: all of it, written as for knot file copy. That asks the cluster and needs its key, so it may do everything. Anything without a bucket and a colon is a path on this machine. One with a colon in its first name is written with ./ before it.\n\n" +
		"Files with the same size and time are left as they are, so an interrupted copy can be run again. Each file is replaced as a whole.",
	Arguments: []cli.Argument{arg("from", "the folder to copy"), arg("to", "the folder its content goes to")},
	Flags: []cli.Flag{
		&cli.StringSliceFlag{Name: "exclude", Usage: "leave out what this matches, as with rsync: a name, *.log, cache/ for folders only, /top for one directly in FROM. Can be given several times"},
		&cli.StringSliceFlag{Name: "exclude-from", Usage: "a file with one such pattern on each line"},
		&cli.StringFlag{Name: "chown", Usage: "force this owner and group on all of the copy instead of keeping them: 33:33, www-data:www-data, 33 for only the owner or :33 for only the group. On a mount only root can give files to others"},
		&cli.BoolFlag{Name: "delete", Usage: "delete from TO what isn't in FROM, but for what is excluded"},
		&cli.BoolFlag{Name: "all", Usage: "also copy files that have the same size and time"},
		&cli.BoolFlag{Name: "dry-run", Aliases: []string{"n"}, Usage: "only show what would be done"},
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
	src, err := stored(from)
	if err != nil {
		return err
	}
	dst, err := stored(to)
	if err != nil {
		return err
	}
	_, _, a := inBucket(from)
	_, _, b := inBucket(to)
	if !a && !b {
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
		fmt.Printf("copied the folder as a whole in %.2f s\n", time.Since(began).Seconds())
		return nil
	}
	fmt.Printf("%scopied %s files (%s), %s folders and %s links in %.1f s\n", would, humanize.Comma(int64(r.Files)),
		humanize.IBytes(r.Bytes), humanize.Comma(int64(r.Folders)), humanize.Comma(int64(r.Links)), time.Since(began).Seconds())
	for _, x := range []struct {
		n    int
		what string
	}{{r.Same, "were there already"}, {r.Changed, "got only another owner, mode or time"}, {r.Deleted, "deleted"}, {r.Gone, "were deleted from the source meanwhile"}} {
		if x.n > 0 {
			fmt.Printf("%s %s\n", humanize.Comma(int64(x.n)), x.what)
		}
	}
	if err != nil {
		return fmt.Errorf("not all is copied, run it again to go on: %w", err)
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
				return "", fmt.Errorf("%s: no empty, . or .. names in a bucket's path", p)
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
		return "", fmt.Errorf("%s: paths on this machine work on Linux only. For one in a bucket write BUCKET:PATH, such as demo:code", p)
	}
	s, ok := mounted(string(info), abs)
	if !ok {
		return "", fmt.Errorf("%s isn't under a SennitFS mount. For one in a bucket write BUCKET:PATH, such as demo:code", p)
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
