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

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

var bucketCommand = &cli.Command{
	Name:  "bucket",
	Usage: "Create, change and delete buckets",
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
				fmt.Fprintln(w, "BUCKET\tCOPIES\tWRITE\tARCHIVE\tSNAPSHOTS\tVERSIONS\tCHUNKS\tITEMS\tSIZE\tQUOTA\tPERMISSIONS\tCREATED")
				for _, b := range l {
					fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", b.Name, b.Copying(), b.Writes(), archiveText(b.Archive), scheduleText(b), versionsText(b), humanize.IBytes(uint64(cmp.Or(int(b.ChunkSize), cs))), b.Files, humanize.IBytes(uint64(b.Bytes)), quotaText(b.Quota), permissions(b), time.Unix(0, b.Created).Format(time.DateTime))
				}
				return nil
			}),
		},
		{
			Name: "create", Usage: "Create a bucket",
			Arguments: []cli.Argument{arg("name", "the new bucket")},
			Flags: append(append(append(owner(), archiveFlags()...), objectFlags("off")...),
				&cli.StringFlag{Name: "copies", Usage: "how many copies to keep of each chunk, with tags to choose the disks: 3, \"3 ssd\", \"2 dc=mel+ssd, 1 dc=syd/dc=per\" (default: 2, or 1 if there is only one machine with chunk servers)"},
				writeCopies("2, or all if there are fewer"),
				&cli.StringFlag{Name: "chunk-size", Usage: "size of the chunks that files are split into, a power of 2 from 4KiB to 4MiB. It can't be changed later. 64KiB is best for large databases and virtual disks, as less is written to the disks (default: the cluster's chunk size)"},
				quotaFlag("none"), permissionsFlag("bucket"),
				mode("file-mode", "0644", "of files made over S3"),
				mode("dir-mode", "0755", "of folders made over S3")),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				files, err := octal(cmd.GetString("file-mode"))
				dirs, err2 := octal(cmd.GetString("dir-mode"))
				copies, groups, err3 := rule(cmd.GetString("copies"))
				w, err4 := givenWrites(cmd, copies)
				size, err5 := chunkSize(cmd.GetString("chunk-size"))
				archive, err6 := givenArchive(cmd, nil)
				most, err7 := givenQuota(cmd)
				posix, err8 := givenPermissions(cmd)
				objects, err9 := givenObjects(cmd)
				if err := errors.Join(err, err2, err3, err4, err5, err6, err7, err8, err9); err != nil {
					return err
				}
				if w == 0 {
					w = meta.DefaultWriteCopies
				}
				if most == nil {
					most = new(uint64)
				}
				b := &meta.CreateBucket{Quota: *most, Posix: posix != nil && *posix, Name: cmd.GetStringArg("name"), Copies: copies, Groups: groups, Archive: archive, WriteCopies: w,
					FileMode: files, DirMode: dirs, UID: cmd.GetUint32("uid"), GID: cmd.GetUint32("gid"), ChunkSize: size}
				if objects, err = forNew(objects, b); err != nil {
					return err
				}
				if _, err = c.CreateBucket(ctx, b); err == nil && objects != nil {
					_, err = c.SetObjects(ctx, objects)
				}
				return err
			}),
		},
		{
			Name: "set", Usage: "Change the settings of a bucket. Changing the copies moves existing data",
			Arguments: []cli.Argument{arg("name", "the bucket")},
			Flags: append(append(archiveFlags(), objectFlags("as it was")...),
				&cli.StringFlag{Name: "copies", Usage: "how many copies to keep of each chunk, with tags to choose the disks, as in \"bucket create\" (default: no change)"},
				writeCopies("as it was"), quotaFlag("as it was"), permissionsFlag("as it was")),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				copies, groups, err := rule(cmd.GetString("copies"))
				w, err2 := givenWrites(cmd, copies)
				most, err3 := givenQuota(cmd)
				posix, err4 := givenPermissions(cmd)
				objects, err5 := givenObjects(cmd)
				if err := errors.Join(err, err2, err3, err4, err5); err != nil {
					return err
				}
				b, err := c.Bucket(ctx, cmd.GetStringArg("name"))
				if err != nil {
					return err
				}
				archive, err := givenArchive(cmd, b.Archive)
				if err != nil {
					return err
				}
				others := copies != 0 || w != 0 || archive != nil || most != nil || posix != nil
				if !others && objects == nil {
					return errors.New("nothing to change: give at least one setting")
				}
				if objects != nil {
					objects.Bucket = b.Name
					if _, err := c.SetObjects(ctx, objects); err != nil || !others {
						return err
					}
				}
				_, err = c.UpdateBucket(ctx, &meta.UpdateBucket{Name: b.Name, Copies: copies, Groups: groups, WriteCopies: w, Archive: archive, Quota: most, Posix: posix})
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
		deleteVersions,
		lifecycleCommand,
		policyCommand,
	},
}

func quotaFlag(otherwise string) cli.Flag {
	return &cli.StringFlag{Name: "quota", Usage: "maximum total size of its files, like 500GB, or \"none\". Extra copies don't count (default: " + otherwise + ")"}
}

func permissionsFlag(otherwise string) cli.Flag {
	return &cli.StringFlag{Name: "permissions", Usage: "permissions for S3 and the web UI: with \"bucket\", access to the bucket gives access to all its files. With \"posix\", the owner, group and mode of each file also apply. Mounts and NFS always use owner, group and mode (default: " + otherwise + ")"}
}

func permissions(b *meta.Bucket) string {
	if b.Posix {
		return "posix"
	}
	return "bucket"
}

// givenPermissions is whether they are to be POSIX, nil if nothing was said.
func givenPermissions(cmd *cli.Command) (*bool, error) {
	var posix bool
	switch s := cmd.GetString("permissions"); s {
	case "":
		return nil, nil
	case "bucket":
	case "posix":
		posix = true
	default:
		return nil, fmt.Errorf("--permissions %q: must be bucket or posix", s)
	}
	return &posix, nil
}

func givenQuota(cmd *cli.Command) (*uint64, error) {
	switch s := cmd.GetString("quota"); s {
	case "":
		return nil, nil
	case "none":
		return new(uint64), nil
	default:
		n, err := humanize.ParseBytes(s)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("--quota %q: must be a size like 500GB, or none", s)
		}
		return &n, nil
	}
}

func quotaText(n uint64) string {
	if n == 0 {
		return "none"
	}
	return humanize.IBytes(n)
}

func rule(s string) (int, []meta.Group, error) {
	if s == "" {
		return 0, nil, nil
	}
	return meta.ParseCopies(s)
}

func archiveFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "archive-copies", Usage: "where to move files that haven't been written to for a while, like \"3 hdd\", or \"none\" to not archive. Reading a file doesn't stop it from being archived. To bring files back, see \"sennit promote\""},
		&cli.StringFlag{Name: "archive-after", Usage: "archive files after this long without writes, like 12h or 7d (default: 7d)"},
	}
}

// givenArchive is what the flags of archiveFlags say, on top of what there was,
// or nil if none is there.
func givenArchive(cmd *cli.Command, was *meta.Archiving) (*meta.Archiving, error) {
	if !cmd.HasFlag("archive-copies") && !cmd.HasFlag("archive-after") {
		return nil, nil
	}
	x := meta.Archiving{}
	if was != nil {
		x = *was
	}
	switch s := cmd.GetString("archive-copies"); s {
	case "none":
		return &meta.Archiving{}, nil
	case "":
		if len(x.Groups) == 0 {
			return nil, errors.New("--archive-copies is missing: it sets where archived files go")
		}
	default:
		var err error
		if x.Groups, err = meta.ParseGroups(s); err != nil {
			return nil, err
		}
	}
	if s := cmd.GetString("archive-after"); s != "" {
		d, err := meta.ParseSpan(s)
		if err != nil {
			return nil, fmt.Errorf("--archive-after: %w", err)
		}
		x.After = int64(d)
	}
	return &x, nil
}

func archiveText(x *meta.Archiving) string {
	if x == nil {
		return "-"
	}
	return meta.ShowGroups(x.Groups) + " after " + meta.ShowSpan(time.Duration(x.After))
}

func writeCopies(otherwise string) cli.Flag {
	return &cli.IntFlag{Name: "write-copies", Usage: "how many copies must be stored before a write is confirmed. The chunk servers make the others right after (default: " + otherwise + ")"}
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
		return 0, fmt.Errorf("--write-copies must be from 1 to the number of copies, %d", copies)
	}
	return n, nil
}

func chunkSize(s string) (uint32, error) {
	if s == "" {
		return 0, nil
	}
	n, err := humanize.ParseBytes(s)
	if err != nil || !meta.ValidChunkSize(n) {
		return 0, errors.New("--chunk-size must be a power of 2 from 4KiB to 4MiB, like 64KiB")
	}
	return uint32(n), nil
}
