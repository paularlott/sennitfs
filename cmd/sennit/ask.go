package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

// load reads the configuration that --config names, and what flags and the
// environment say instead.
func load(cmd *cli.Command) (*app.Config, error) {
	return app.LoadFor(cmd, cmd.GetString("config"))
}

// connecting adds the flags for reaching a cluster to a command, or to all in it.
func connecting(c *cli.Command) *cli.Command {
	if c.Run != nil {
		c.Flags = append(c.Flags, app.ConnectFlags()...)
	}
	for _, sub := range c.Commands {
		connecting(sub)
	}
	return c
}

// ask makes a command of what asks a running cluster. What fn writes is
// lined up in columns.
func ask(fn func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error) func(context.Context, *cli.Command) error {
	return func(ctx context.Context, cmd *cli.Command) error {
		conf, err := load(cmd)
		if err != nil {
			return err
		}
		remote, err := conf.Remote()
		if err != nil {
			return err
		}
		c := client.New(client.Config{Cluster: remote, Gateway: fmt.Sprintf("cli-%d-%d", os.Getpid(), time.Now().UnixNano()), Kind: "cli", Patience: 15 * time.Second})
		defer c.Close()
		w := tabwriter.NewWriter(os.Stdout, 0, 8, 2, ' ', 0)
		defer w.Flush()
		return fn(ctx, cmd, c, w)
	}
}

// confirm asks before something is done, unless --yes was given.
func confirm(ctx context.Context, cmd *cli.Command, question string) error {
	if cmd.GetBool("yes") {
		return nil
	}
	fmt.Fprint(os.Stderr, question+" [y/N] ")
	answer := make(chan string, 1)
	go func() {
		a, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			fmt.Fprintln(os.Stderr)
		}
		answer <- strings.ToLower(strings.TrimSpace(a))
	}()
	select {
	case a := <-answer:
		if a == "y" || a == "yes" {
			return nil
		}
	case <-ctx.Done(): // interrupted
		fmt.Fprintln(os.Stderr)
	}
	return errors.New("nothing was changed (--yes goes on without asking)")
}

// drainQuestion says what would be emptied: with no folder given that is all of
// a server, which is easily not what was meant.
func drainQuestion(s *meta.Status, name, disk string) (string, error) {
	i := slices.IndexFunc(s.Servers, func(x meta.ServerStatus) bool { return x.ID == name })
	if i < 0 {
		return "", fmt.Errorf("no chunk server is called %q", name)
	}
	var all []string
	for _, d := range s.Servers[i].DiskStats {
		if disk != "" && (d.Path == disk || d.ID == disk) {
			return fmt.Sprintf("Drain only %s on %s (%d chunks)? They move to other disks.", d.Path, name, d.Chunks), nil
		}
		all = append(all, d.Path)
	}
	if disk != "" {
		return "", fmt.Errorf("%s has no disk %q, it has: %s", name, disk, strings.Join(all, ", "))
	}
	return fmt.Sprintf("Drain ALL of %s (%s)? Its chunks are copied to other servers.", name, strings.Join(all, ", ")), nil
}

func arg(name, usage string) cli.Argument {
	return &cli.StringArg{Name: name, Usage: usage, Required: true}
}

func owner() []cli.Flag {
	return []cli.Flag{
		&cli.Uint32Flag{Name: "uid", Usage: "owner"},
		&cli.Uint32Flag{Name: "gid", Usage: "group"},
	}
}

func access() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "admin", Usage: "may do anything"},
		&cli.StringFlag{Name: "read", Usage: "buckets to read, by comma; \"*\" for all"},
		&cli.StringFlag{Name: "write", Usage: "buckets to read and write, by comma; \"*\" for all"},
	}
}

// mode is a flag for permissions, in octal as chmod takes them.
func mode(name, def, usage string) cli.Flag {
	return &cli.StringFlag{Name: name, DefaultValue: def, Usage: usage, ValidateFlag: func(cmd *cli.Command) error {
		if _, err := octal(cmd.GetString(name)); err != nil {
			return fmt.Errorf("--%s %q isn't a mode such as %s", name, cmd.GetString(name), def)
		}
		return nil
	}}
}

func octal(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 8, 12)
	return uint32(v), err
}

func grants(cmd *cli.Command) (l []meta.Grant) {
	comma := func(r rune) bool { return r == ',' }
	for _, b := range strings.FieldsFunc(cmd.GetString("read"), comma) {
		l = append(l, meta.Grant{Bucket: b})
	}
	for _, b := range strings.FieldsFunc(cmd.GetString("write"), comma) {
		l = append(l, meta.Grant{Bucket: b, Write: true})
	}
	return l
}

var statusCommand = &cli.Command{
	Name:  "status",
	Usage: "Show masters, chunk servers and chunks",
	Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
		return status(ctx, c, w)
	}),
}

func writeCopies(otherwise string) cli.Flag {
	return &cli.IntFlag{Name: "write-copies", Usage: "how many of the copies a write waits for, the chunk servers make the others right after (default: " + otherwise + ")"}
}

// givenWrites is what --write-copies says, 0 if it isn't there.
func givenWrites(cmd *cli.Command, copies int) (int, error) {
	if !cmd.HasFlag("write-copies") {
		return 0, nil
	}
	n := cmd.GetInt("write-copies")
	if n < 1 || n > copies {
		return 0, fmt.Errorf("--write-copies has to be from 1 to the number of copies, %d", copies)
	}
	return n, nil
}

func chunkSize(s string) (uint32, error) {
	if s == "" {
		return 0, nil
	}
	n, err := humanize.ParseBytes(s)
	if err != nil || !meta.ValidChunkSize(n) {
		return 0, errors.New("--chunk-size has to be a power of 2 from 4KiB to 4MiB, like 64KiB")
	}
	return uint32(n), nil
}

var bucketCommand = &cli.Command{
	Name:  "bucket",
	Usage: "Manage buckets",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List buckets",
			Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				l, err := c.Buckets(ctx)
				if err != nil {
					return err
				}
				cs, err := c.ChunkSize(ctx)
				if err != nil {
					return err
				}
				fmt.Fprintln(w, "BUCKET\tCOPIES\tWRITE\tCHUNKS\tITEMS\tSIZE\tCREATED")
				for _, b := range l {
					fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%d\t%s\t%s\n", b.Name, b.Copies, b.Writes(), humanize.IBytes(uint64(cmp.Or(int(b.ChunkSize), cs))), b.Files, humanize.IBytes(uint64(b.Bytes)), time.Unix(0, b.Created).Format(time.DateTime))
				}
				return nil
			}),
		},
		{
			Name: "create", Usage: "Make a bucket",
			Arguments: []cli.Argument{arg("name", "the new bucket")},
			Flags: append(owner(),
				&cli.IntFlag{Name: "copies", DefaultValue: 2, Usage: "machines each chunk is on"},
				writeCopies("2, or all if there are fewer"),
				&cli.StringFlag{Name: "chunk-size", Usage: "what its files are cut in, a power of 2 from 4KiB to 4MiB, fixed from then on. 64KiB suits databases and disks of virtual machines (default: the cluster's)"},
				mode("file-mode", "0644", "of files made over S3"),
				mode("dir-mode", "0755", "of folders made over S3")),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				files, err := octal(cmd.GetString("file-mode"))
				dirs, err2 := octal(cmd.GetString("dir-mode"))
				w, err3 := givenWrites(cmd, cmd.GetInt("copies"))
				size, err4 := chunkSize(cmd.GetString("chunk-size"))
				if err := errors.Join(err, err2, err3, err4); err != nil {
					return err
				}
				if w == 0 {
					w = meta.DefaultWriteCopies
				}
				_, err = c.CreateBucket(ctx, &meta.CreateBucket{Name: cmd.GetStringArg("name"), Copies: cmd.GetInt("copies"), WriteCopies: w,
					FileMode: files, DirMode: dirs, UID: cmd.GetUint32("uid"), GID: cmd.GetUint32("gid"), ChunkSize: size})
				return err
			}),
		},
		{
			Name: "copies", Usage: "Change how many machines each chunk is on",
			Arguments: []cli.Argument{arg("name", "the bucket"), &cli.IntArg{Name: "copies", Usage: "how many", Required: true}},
			Flags:     []cli.Flag{writeCopies("as it was")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				w, err := givenWrites(cmd, cmd.GetIntArg("copies"))
				if err != nil {
					return err
				}
				_, err = c.UpdateBucket(ctx, &meta.UpdateBucket{Name: cmd.GetStringArg("name"), Copies: cmd.GetIntArg("copies"), WriteCopies: w})
				return err
			}),
		},
		{
			Name: "delete", Usage: "Delete an empty bucket",
			Arguments: []cli.Argument{arg("name", "the bucket")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.DeleteBucket(ctx, cmd.GetStringArg("name"))
			}),
		},
	},
}

var userCommand = &cli.Command{
	Name:  "user",
	Usage: "Manage S3 users",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List users, without their secrets",
			Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				l, err := c.Users(ctx)
				if err != nil {
					return err
				}
				fmt.Fprintln(w, "NAME\tACCESS KEY\tUID:GID\tACCESS")
				for _, u := range l {
					fmt.Fprintf(w, "%s\t%s\t%d:%d\t%s\n", u.Name, u.Key, u.UID, u.GID, can(u))
				}
				return nil
			}),
		},
		{
			Name: "create", Usage: "Make a user and show the secret, once",
			Arguments: []cli.Argument{arg("name", "the new user")},
			Flags: append(append(access(), owner()...),
				&cli.StringFlag{Name: "key", Usage: "access key; made up unless given"},
				&cli.StringFlag{Name: "secret-file", Usage: "file with the secret; made up unless given"}),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				secret := ""
				if f := cmd.GetString("secret-file"); f != "" {
					b, err := os.ReadFile(f)
					if err != nil {
						return err
					}
					if secret = strings.TrimSpace(string(b)); secret == "" {
						return fmt.Errorf("%s has no secret in it", f)
					}
				}
				u, err := c.PutUser(ctx, meta.User{Name: cmd.GetStringArg("name"), Key: cmd.GetString("key"), Admin: cmd.GetBool("admin"),
					UID: cmd.GetUint32("uid"), GID: cmd.GetUint32("gid"), Grants: grants(cmd)}, secret)
				if err != nil {
					return err
				}
				fmt.Fprintf(w, "access key\t%s\n", u.User.Key)
				if secret == "" {
					fmt.Fprintf(w, "secret key\t%s\n", u.Secret)
					fmt.Fprintln(w, "The secret can't be shown again.")
				}
				return nil
			}),
		},
		{
			Name: "access", Usage: "Change what a user may do",
			Description: "The flags say all that the user may do from now on. What isn't given is taken away.",
			Arguments:   []cli.Argument{arg("key", "the user's access key")},
			Flags:       access(),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				l, err := c.Users(ctx)
				if err != nil {
					return err
				}
				key := cmd.GetStringArg("key")
				i := slices.IndexFunc(l, func(u *meta.User) bool { return u.Key == key })
				if i < 0 {
					return fmt.Errorf("no user has access key %q", key)
				}
				u := *l[i]
				u.Admin, u.Grants = cmd.GetBool("admin"), grants(cmd)
				_, err = c.PutUser(ctx, u, "")
				return err
			}),
		},
		{
			Name: "delete", Usage: "Delete a user",
			Arguments: []cli.Argument{arg("key", "the user's access key")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.DeleteUser(ctx, cmd.GetStringArg("key"))
			}),
		},
	},
}

var serverCommand = &cli.Command{
	Name:  "server",
	Usage: "Manage chunk servers",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List chunk servers and their disks",
			Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				s, err := c.Status(ctx)
				if err != nil {
					return err
				}
				servers(w, s)
				return nil
			}),
		},
		{
			Name: "drain", Usage: "Move everything off a chunk server, or off one of its disks: status shows how far it is",
			Arguments: []cli.Argument{arg("name", "the chunk server"), &cli.StringArg{Name: "disk", Usage: "the folder of the one disk to empty"}},
			Flags:     []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				name, disk := cmd.GetStringArg("name"), cmd.GetStringArg("disk")
				s, err := c.Status(ctx)
				if err != nil {
					return err
				}
				q, err := drainQuestion(s, name, disk)
				if err != nil {
					return err
				}
				if err := confirm(ctx, cmd, q); err != nil {
					return err
				}
				return c.DrainDisk(ctx, name, disk, true)
			}),
		},
		{
			Name: "undrain", Usage: "Use a drained chunk server or disk again",
			Arguments: []cli.Argument{arg("name", "the chunk server"), &cli.StringArg{Name: "disk", Usage: "the folder of the one disk"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.DrainDisk(ctx, cmd.GetStringArg("name"), cmd.GetStringArg("disk"), false)
			}),
		},
		{
			Name: "forget", Usage: "Remove a chunk server that is gone for good",
			Arguments: []cli.Argument{arg("name", "the chunk server")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.Do(ctx, "server-forget", &meta.ForgetServer{ID: cmd.GetStringArg("name")}, nil)
			}),
		},
	},
}

// can says what a user may do.
func can(u *meta.User) string {
	if u.Admin {
		return "admin"
	}
	var l []string
	for _, g := range u.Grants {
		if g.Write {
			l = append(l, g.Bucket+" (write)")
		} else {
			l = append(l, g.Bucket+" (read)")
		}
	}
	return strings.Join(l, ", ")
}

func status(ctx context.Context, c *client.Client, w *tabwriter.Writer) error {
	s, err := c.Status(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "MASTER\tADDRESS\tSTATE\tEPOCH\tLAST ENTRY\tAPPLIED")
	for _, m := range s.Masters {
		mode := m.Mode
		if !m.Reachable {
			mode = fmt.Sprintf("NOT ANSWERING for %.0fs", m.SecondsSinceSeen)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\n", m.ID, m.Addr, mode, m.Epoch, m.LastIndex, m.Applied)
	}
	fmt.Fprintln(w)
	servers(w, s)
	fmt.Fprintln(w)
	r := s.Repair
	if r.LastRound == 0 {
		fmt.Fprintln(w, "chunks\tnot looked through yet by this master")
	} else {
		fmt.Fprintf(w, "chunks\t%d, looked through %s\n", r.Scanned, humanize.Time(time.Unix(0, r.LastRound)))
		fmt.Fprintf(w, "too few copies\t%d\n", r.Under)
		fmt.Fprintf(w, "too many copies\t%d\n", r.Over)
		fmt.Fprintf(w, "no copy left\t%d\n", r.Lost)
		fmt.Fprintf(w, "unused\t%d\n", r.Unused)
	}
	fmt.Fprintf(w, "just written\t%d get their other copies now\n", r.Waiting)
	fmt.Fprintf(w, "being repaired\t%d (%d copies made, %d removed since this master became active)\n", r.Repairing, r.CopiesMade, r.CopiesCut)
	b := s.Balance
	switch {
	case b.Off:
		fmt.Fprintln(w, "evening out disks\tswitched off")
	case b.Moving:
		fmt.Fprintf(w, "evening out disks\tmoving chunks, about %s left (%d moved since this master became active)\n", humanize.IBytes(b.Left), b.Moved)
	default:
		fmt.Fprintf(w, "evening out disks\tnothing to move (%d moved since this master became active)\n", b.Moved)
	}
	for _, d := range b.Drains {
		what, state := d.Server, "being counted"
		if d.Disk != "" {
			what += " " + d.Disk
		}
		if d.Known && d.Left == 0 {
			state = "empty, can be taken away"
		} else if d.Known {
			state = fmt.Sprintf("%d chunks left", d.Left)
		}
		fmt.Fprintf(w, "draining %s\t%s\n", what, state)
	}
	return nil
}

func servers(w *tabwriter.Writer, s *meta.Status) {
	fmt.Fprintln(w, "CHUNK SERVER\tMACHINE\tSTATE\tDISK\tUSED\tFREE\tCHUNKS")
	for _, x := range s.Servers {
		state := "up"
		if !x.Up {
			state = fmt.Sprintf("DOWN for %s", time.Duration(x.DownFor*1e9).Round(time.Second))
		}
		if x.Draining {
			state += ", draining"
		}
		if len(x.DiskStats) == 0 {
			fmt.Fprintf(w, "%s\t%s\t%s\t\t\t\t\n", x.ID, x.Machine, state)
		}
		for _, d := range x.DiskStats {
			state := state
			if slices.Contains(x.DrainDisks, d.ID) {
				state += ", draining"
			}
			if d.Error != "" {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\tFAILED: %s\t\t\n", x.ID, x.Machine, state, d.Path, d.Error)
				continue
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\n", x.ID, x.Machine, state, d.Path, humanize.IBytes(d.Used), humanize.IBytes(d.Free), d.Chunks)
		}
	}
	var on, off []string
	for _, x := range s.Servers {
		if x.Second != "" {
			on = append(on, x.ID+" ("+x.Second+")")
		} else {
			off = append(off, x.ID)
		}
	}
	if len(on) > 0 {
		fmt.Fprintf(w, "\nOn the second network: %s\n", strings.Join(on, ", "))
		if len(off) > 0 {
			fmt.Fprintf(w, "Not on it: %s\n", strings.Join(off, ", "))
		}
	}
}
