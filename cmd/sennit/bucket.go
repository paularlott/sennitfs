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
	Usage: "Make, change and delete buckets",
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
			Name: "create", Usage: "Make a bucket",
			Arguments: []cli.Argument{arg("name", "the new bucket")},
			Flags: append(append(append(owner(), archiveFlags()...), objectFlags("off")...),
				&cli.StringFlag{Name: "copies", Usage: "how many copies of each chunk, and on disks with which tags: 3, \"3 ssd\", \"2 dc=mel+ssd, 1 dc=syd/dc=per\" (default: 2, or 1 if there is only one machine with chunk servers)"},
				writeCopies("2, or all if there are fewer"),
				&cli.StringFlag{Name: "chunk-size", Usage: "what its files are cut in, a power of 2 from 4KiB to 4MiB, fixed from then on. 64KiB suits large databases and virtual disks: less is written to the disks (default: the cluster's)"},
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
			Name: "set", Usage: "Change a bucket's copies, archiving, quota, permissions, versions and locks. With other copies what is there moves",
			Arguments: []cli.Argument{arg("name", "the bucket")},
			Flags: append(append(archiveFlags(), objectFlags("as it was")...),
				&cli.StringFlag{Name: "copies", Usage: "how many copies of each chunk, and on disks with which tags, as with create (default: as it was)"},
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
					return errors.New("nothing to change was given")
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
	return &cli.StringFlag{Name: "quota", Usage: "how large its files may get together, like 500GB, or \"none\". Each counts once, however many copies there are (default: " + otherwise + ")"}
}

func permissionsFlag(otherwise string) cli.Flag {
	return &cli.StringFlag{Name: "permissions", Usage: "what S3 and the web UI go by: \"bucket\", a user's right to the bucket is all they need, or \"posix\", owner, group and mode of files count as well, for the user's uid and groups. Mounts and NFS always go by those (default: " + otherwise + ")"}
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
		return nil, fmt.Errorf("--permissions %q: it is bucket or posix", s)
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
			return nil, fmt.Errorf("--quota %q: it is a size like 500GB, or none", s)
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
		&cli.StringFlag{Name: "archive-copies", Usage: "where the copies of what wasn't written for a while go, like \"3 hdd\", \"none\" to leave them where they are. Reading makes no difference, see also sennit promote"},
		&cli.StringFlag{Name: "archive-after", Usage: "how long that is, like 12h or 7d (default: 7d)"},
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
			return nil, errors.New("--archive-copies is missing: it says where old chunks go")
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
