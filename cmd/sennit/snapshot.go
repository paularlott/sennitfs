package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/meta"
)

var snapshotCommand = &cli.Command{
	Name:  "snapshot",
	Usage: "Keep what a bucket had at a time, read-only",
	Description: "A snapshot is there at once and takes no room of its own. It then keeps the content that is changed or deleted in the bucket until it is deleted itself. Nobody can change one, and with --lock nobody can delete it before its time either.\n\n" +
		"They are in the folder .snapshots of the bucket, over S3, NFS and a mount. It isn't listed, so that nothing walks through it by accident: \"ls BUCKET/.snapshots\" shows them. \"sennit clone demo:.snapshots/NAME/site demo:site-before\" brings a folder back.",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List the snapshots of a bucket, or how many each bucket has and when they are made",
			Arguments: []cli.Argument{&cli.StringArg{Name: "bucket", Usage: "the bucket (default: all, in short)"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				if name := cmd.GetStringArg("bucket"); name != "" {
					l, err := c.Snapshots(ctx, name)
					if err != nil {
						return err
					}
					fmt.Fprintln(w, "SNAPSHOT\tMADE\tKEPT UNTIL\tITEMS\tSIZE THEN")
					for _, s := range l {
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.Name, time.Unix(0, s.At).Format(time.DateTime), keptUntil(s), humanize.Comma(s.Files), humanize.IBytes(uint64(s.Bytes)))
					}
					return nil
				}
				all, err := c.Buckets(ctx)
				if err != nil {
					return err
				}
				fmt.Fprintln(w, "BUCKET\tSCHEDULE\tSNAPSHOTS\tLAST\tFOLDER")
				for _, b := range all {
					l, err := c.Snapshots(ctx, b.Name)
					if err != nil {
						return err
					}
					last := "-"
					if len(l) > 0 {
						last = humanize.Time(time.Unix(0, l[len(l)-1].At))
					}
					fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", b.Name, scheduleText(b), len(l), last, b.SnapshotFolder())
				}
				return nil
			}),
		},
		{
			Name: "create", Usage: "Make a snapshot now",
			Arguments: []cli.Argument{arg("bucket", "the bucket"), &cli.StringArg{Name: "name", Usage: "the snapshot's name (default: the time)"}},
			Flags: []cli.Flag{&cli.StringFlag{Name: "keep", Usage: "delete it after this time, like 12h, 30d or 8w (default: it stays until it is deleted)"},
				&cli.BoolFlag{Name: "lock", Usage: "nobody can delete it before that time, not even an admin. Needs --keep, and can't be undone"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				r := &meta.TakeSnapshot{Bucket: cmd.GetStringArg("bucket"), Name: cmd.GetStringArg("name"), Lock: cmd.GetBool("lock")}
				if r.Name == "" {
					r.Name = master.SnapshotName(time.Now()) + time.Now().Format("05")
				}
				if s := cmd.GetString("keep"); s != "" {
					d, err := meta.ParseSpan(s)
					if err != nil {
						return fmt.Errorf("--keep: %w", err)
					}
					r.Keep = int64(d)
				} else if r.Lock {
					return errors.New("--lock needs --keep, for how long")
				}
				s, err := c.TakeSnapshot(ctx, r)
				if err != nil {
					return err
				}
				b, err := c.Bucket(ctx, r.Bucket)
				if err != nil {
					return err
				}
				fmt.Printf("%s:%s/%s\n", b.Name, b.SnapshotFolder(), s.Name)
				return nil
			}),
		},
		{
			Name: "delete", Usage: "Delete a snapshot, and with it the content that only it has",
			Arguments: []cli.Argument{arg("bucket", "the bucket"), arg("name", "the snapshot")},
			Flags:     []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				b, name := cmd.GetStringArg("bucket"), cmd.GetStringArg("name")
				if err := confirm(ctx, cmd, fmt.Sprintf("Delete snapshot %s of bucket %s for good?", name, b)); err != nil {
					return err
				}
				return c.DeleteSnapshot(ctx, b, name)
			}),
		},
		{
			Name: "schedule", Usage: "Have snapshots made and deleted by themselves",
			Description: "Each rule is how often and how long to keep, like 1h=2d, daily=30d or weekly=12w. They take the place of the rules there were, and \"none\" ends them. Without any, the present ones are shown.\n\n" +
				"With \",lock\" after it, like daily=30d,lock, nobody can delete such a snapshot before its time, not even an admin. Those made can't be unlocked: ending the rule only stops new ones.\n\n" +
				"The active master makes them on the hour or at midnight, by its clock. If several are due at once one is made, and kept for the longest time. A changed rule is for snapshots made from then on.",
			Arguments: []cli.Argument{arg("bucket", "the bucket")},
			MaxArgs:   10,
			Flags:     []cli.Flag{&cli.StringFlag{Name: "folder", Usage: "the folder of the bucket to have them in, which has to begin with a dot (default: as it was, at first .snapshots)"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				r := &meta.SetSnapshots{Bucket: cmd.GetStringArg("bucket"), Folder: cmd.GetString("folder")}
				b, err := c.Bucket(ctx, r.Bucket)
				if err != nil {
					return err
				}
				if l := cmd.GetArgs(); len(l) == 1 && l[0] == "none" {
					r.Rules = &[]meta.SnapRule{}
				} else if len(l) > 0 {
					r.Rules = &[]meta.SnapRule{}
					var errs []error
					for _, s := range l {
						x, err := meta.ParseSnapRule(s)
						errs = append(errs, err)
						*r.Rules = append(*r.Rules, x)
					}
					if err := errors.Join(errs...); err != nil {
						return err
					}
				}
				if r.Rules != nil || r.Folder != "" {
					if b, err = c.SetSnapshots(ctx, r); err != nil {
						return err
					}
				}
				fmt.Printf("%s: %s in %s\n", b.Name, scheduleText(b), b.SnapshotFolder())
				return nil
			}),
		},
	},
}

func scheduleText(b *meta.Bucket) string {
	if len(b.SnapRules()) == 0 {
		return "none"
	}
	return meta.ShowSnapRules(b.SnapRules())
}

func keptUntil(s *meta.Snapshot) string {
	switch {
	case s.Locked != 0 && s.Locked == s.Until:
		return time.Unix(0, s.Until).Format(time.DateTime) + ", locked"
	case s.Locked != 0:
		return time.Unix(0, s.Until).Format(time.DateTime) + ", locked until " + time.Unix(0, s.Locked).Format(time.DateTime)
	case s.Until != 0:
		return time.Unix(0, s.Until).Format(time.DateTime)
	case strings.HasPrefix(s.For, "send-"):
		return "the next send"
	}
	return "deleted"
}
