package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/tree"
)

var cpCommand = &cli.Command{
	Name:  "cp",
	Usage: "Copy a folder within the storage",
	Description: "What is in FROM is then in TO, which is made if it isn't there. No content is read or sent: the new files share the stored chunks of the old ones, and changing one doesn't change the other.\n\n" +
		"FROM and TO are a bucket or a folder in one, such as demo/code. One that begins with / or . is a path on this machine, on Linux and under a Sennit mount.\n\n" +
		"Files with the same size and time are left as they are, so an interrupted copy can be run again. Each file is replaced as a whole.",
	Arguments: []cli.Argument{arg("from", "the folder to copy"), arg("to", "the folder its content goes to")},
	Flags: []cli.Flag{
		&cli.StringSliceFlag{Name: "exclude", Usage: "leave out what this matches, as with rsync: a name, *.log, cache/ for folders only, /top for one directly in FROM. Can be given several times"},
		&cli.StringSliceFlag{Name: "exclude-from", Usage: "a file with one such pattern on each line"},
		&cli.StringFlag{Name: "chown", Usage: "owner and group of the copy, such as 33:33; as in FROM unless given"},
		&cli.BoolFlag{Name: "delete", Usage: "delete from TO what isn't in FROM, but for what is excluded"},
		&cli.BoolFlag{Name: "all", Usage: "also copy files that have the same size and time"},
		&cli.BoolFlag{Name: "dry-run", Aliases: []string{"n"}, Usage: "only show what would be done"},
		&cli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "show each file and folder"},
	},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
		o := tree.Options{Delete: cmd.GetBool("delete"), All: cmd.GetBool("all"), DryRun: cmd.GetBool("dry-run")}
		for _, p := range cmd.GetStringSlice("exclude") {
			if err := o.Exclude.Exclude(p); err != nil {
				return err
			}
		}
		for _, f := range cmd.GetStringSlice("exclude-from") {
			b, err := os.ReadFile(f)
			if err == nil {
				err = o.Exclude.Lines(string(b))
			}
			if err != nil {
				return fmt.Errorf("--exclude-from %s: %w", f, err)
			}
		}
		var err error
		if o.UID, o.GID, err = owners(cmd.GetString("chown")); err != nil {
			return err
		}
		from, err := stored(cmd.GetStringArg("from"))
		if err != nil {
			return err
		}
		to, err := stored(cmd.GetStringArg("to"))
		if err != nil {
			return err
		}
		if o.DryRun || cmd.GetBool("verbose") {
			o.Say = func(what, path string) { fmt.Fprintf(os.Stdout, "%-6s %s\n", what, path) }
		}
		began := time.Now()
		r, err := tree.Copy(ctx, c, from, to, o)
		if r != nil {
			would := ""
			if o.DryRun {
				would = "would have "
			}
			fmt.Fprintf(w, "%scopied %s files (%s), %s folders and %s links in %.1f s\n", would, humanize.Comma(int64(r.Files)),
				humanize.IBytes(r.Bytes), humanize.Comma(int64(r.Folders)), humanize.Comma(int64(r.Links)), time.Since(began).Seconds())
			for _, x := range []struct {
				n    int
				what string
			}{{r.Same, "were there already"}, {r.Changed, "got only another owner, mode or time"}, {r.Deleted, "deleted"}, {r.Gone, "were deleted from the source meanwhile"}} {
				if x.n > 0 {
					fmt.Fprintf(w, "%s %s\n", humanize.Comma(int64(x.n)), x.what)
				}
			}
		}
		if err != nil && r != nil {
			return fmt.Errorf("not all is copied, run it again to go on: %w", err)
		}
		return err
	}),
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

// stored returns the bucket and path for what was given to a command. One on
// this machine has to be under a mount.
func stored(p string) (string, error) {
	if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, ".") {
		return p, nil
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
		return "", fmt.Errorf("%s: paths on this machine work on Linux only. Give a bucket and path, such as demo/code", p)
	}
	s, ok := mounted(string(info), abs)
	if !ok {
		return "", fmt.Errorf("%s isn't under a Sennit mount. Give a path that is, or a bucket and path such as demo/code", p)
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
		at := unescape(f[4])
		rest, ok := strings.CutPrefix(path+"/", strings.TrimSuffix(at, "/")+"/")
		if !ok || len(at) < len(best) {
			continue
		}
		best, found = at, "" // of several at one place the last is on top
		if src, ok := strings.CutPrefix(unescape(f[dash+2]), "sennit:/"); ok && f[dash+1] == "fuse.sennit" {
			found = strings.Trim(filepath.Join("/", src, unescape(f[3]), rest), "/")
			if found == "" {
				found = "/"
			}
		}
	}
	return found, found != ""
}

// unescape undoes how the kernel writes spaces and such, as \040.
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
