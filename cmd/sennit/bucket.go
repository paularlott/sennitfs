package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
				&cli.IntFlag{Name: "copies", Usage: "machines each chunk is on (default: 2, or 1 if there is only one with chunk servers)"},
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
