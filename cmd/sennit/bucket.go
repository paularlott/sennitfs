package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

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
				fmt.Fprintln(w, "BUCKET\tCOPIES\tWRITE\tIDLE\tCHUNKS\tITEMS\tSIZE\tCREATED")
				for _, b := range l {
					fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%d\t%s\t%s\n", b.Name, b.Copying(), b.Writes(), idleText(b.Idle), humanize.IBytes(uint64(cmp.Or(int(b.ChunkSize), cs))), b.Files, humanize.IBytes(uint64(b.Bytes)), time.Unix(0, b.Created).Format(time.DateTime))
				}
				return nil
			}),
		},
		{
			Name: "create", Usage: "Make a bucket",
			Arguments: []cli.Argument{arg("name", "the new bucket")},
			Flags: append(append(owner(), idleFlags()...),
				&cli.StringFlag{Name: "copies", Usage: "how many copies of each chunk, and on disks with which tags: 3, \"3 ssd\", \"2 dc=mel+ssd, 1 dc=syd/dc=per\" (default: 2, or 1 if there is only one machine with chunk servers)"},
				writeCopies("2, or all if there are fewer"),
				&cli.StringFlag{Name: "chunk-size", Usage: "what its files are cut in, a power of 2 from 4KiB to 4MiB, fixed from then on. 64KiB suits databases and disks of virtual machines (default: the cluster's)"},
				mode("file-mode", "0644", "of files made over S3"),
				mode("dir-mode", "0755", "of folders made over S3")),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				files, err := octal(cmd.GetString("file-mode"))
				dirs, err2 := octal(cmd.GetString("dir-mode"))
				copies, groups, err3 := rule(cmd.GetString("copies"))
				w, err4 := givenWrites(cmd, copies)
				size, err5 := chunkSize(cmd.GetString("chunk-size"))
				idle, err6 := givenIdle(cmd, nil)
				if err := errors.Join(err, err2, err3, err4, err5, err6); err != nil {
					return err
				}
				if w == 0 {
					w = meta.DefaultWriteCopies
				}
				_, err = c.CreateBucket(ctx, &meta.CreateBucket{Name: cmd.GetStringArg("name"), Copies: copies, Groups: groups, Idle: idle, WriteCopies: w,
					FileMode: files, DirMode: dirs, UID: cmd.GetUint32("uid"), GID: cmd.GetUint32("gid"), ChunkSize: size})
				return err
			}),
		},
		{
			Name: "copies", Usage: "Change how many copies each chunk has and where, what is there moves",
			Arguments: []cli.Argument{arg("name", "the bucket"), &cli.StringArg{Name: "copies", Usage: "as --copies of create: 3, \"3 ssd\", \"2 dc=mel, 1 dc=syd\" (default: as it was)"}},
			Flags:     append(idleFlags(), writeCopies("as it was")),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				copies, groups, err := rule(cmd.GetStringArg("copies"))
				w, err2 := givenWrites(cmd, copies)
				if err := errors.Join(err, err2); err != nil {
					return err
				}
				b, err := c.Bucket(ctx, cmd.GetStringArg("name"))
				if err != nil {
					return err
				}
				idle, err := givenIdle(cmd, b.Idle)
				if err != nil {
					return err
				}
				if copies == 0 && w == 0 && idle == nil {
					return errors.New("nothing to change was given")
				}
				_, err = c.UpdateBucket(ctx, &meta.UpdateBucket{Name: b.Name, Copies: copies, Groups: groups, WriteCopies: w, Idle: idle})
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

func rule(s string) (int, []meta.Group, error) {
	if s == "" {
		return 0, nil, nil
	}
	return meta.ParseCopies(s)
}

func idleFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "idle-copies", Usage: "where the copies of chunks go that weren't read for a while, like \"3 hdd\", \"none\" to leave them where they are"},
		&cli.StringFlag{Name: "idle-after", Usage: "how long that is, like 12h or 7d (default: 7d)"},
		&cli.IntFlag{Name: "wake-reads", Usage: "read this often, an idle chunk goes back (default: 2)"},
		&cli.StringFlag{Name: "wake-within", Usage: "within this time (default: 15m)"},
	}
}

// givenIdle is what the flags of idleFlags say, on top of what there was, or nil
// if none is there.
func givenIdle(cmd *cli.Command, was *meta.Idling) (*meta.Idling, error) {
	any := false
	for _, name := range []string{"idle-copies", "idle-after", "wake-reads", "wake-within"} {
		any = any || cmd.HasFlag(name)
	}
	if !any {
		return nil, nil
	}
	x := meta.Idling{}
	if was != nil {
		x = *was
	}
	switch s := cmd.GetString("idle-copies"); s {
	case "none":
		return &meta.Idling{}, nil
	case "":
		if len(x.Groups) == 0 {
			return nil, errors.New("--idle-copies is missing: it says where idle chunks go")
		}
	default:
		var err error
		if x.Groups, err = meta.ParseGroups(s); err != nil {
			return nil, err
		}
	}
	for name, to := range map[string]*int64{"idle-after": &x.After, "wake-within": &x.Within} {
		if s := cmd.GetString(name); s != "" {
			d, err := days(s)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("--%s: %q isn't a time like 7d, 12h or 15m", name, s)
			}
			*to = int64(d)
		}
	}
	if cmd.HasFlag("wake-reads") {
		if x.Reads = cmd.GetInt("wake-reads"); x.Reads < 1 {
			return nil, errors.New("--wake-reads has to be 1 or more")
		}
	}
	return &x, nil
}

// days reads a duration that can also be in days.
func days(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		x, err := strconv.ParseFloat(n, 64)
		return time.Duration(x * float64(24*time.Hour)), err
	}
	return time.ParseDuration(s)
}

func idleText(x *meta.Idling) string {
	if x == nil {
		return "-"
	}
	after := time.Duration(x.After).String()
	if d := time.Duration(x.After); d%(24*time.Hour) == 0 {
		after = fmt.Sprintf("%dd", d/(24*time.Hour))
	}
	return meta.ShowGroups(x.Groups) + " after " + after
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
	if copies == 0 {
		copies = 9 // not given
	}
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
