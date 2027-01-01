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
	Usage: "Create and manage read-only snapshots of buckets",
	Description: "A snapshot is ready immediately and only uses space for what changes in the bucket afterwards. Nobody can change a snapshot. With --lock, nobody can delete it before its time is over either.\n\n" +
		"Snapshots are in the hidden folder .snapshots of the bucket, over S3, NFS and mounts. The folder doesn't show up when you list the bucket, but \"ls BUCKET/.snapshots\" works. To restore a folder: \"sennit clone demo:.snapshots/NAME/site demo:site-before\".",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List the snapshots of a bucket, or show the schedule and number of snapshots for all buckets",
			Arguments: []cli.Argument{&cli.StringArg{Name: "bucket", Usage: "the bucket (default: a summary of all buckets)"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				if name := cmd.GetStringArg("bucket"); name != "" {
					l, err := c.Snapshots(ctx, name)
					if err != nil {
						return err
					}
					fmt.Fprintln(w, "SNAPSHOT\tCREATED\tKEPT UNTIL\tITEMS\tSIZE THEN")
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
			Name: "create", Usage: "Create a snapshot now",
			Arguments: []cli.Argument{arg("bucket", "the bucket"), &cli.StringArg{Name: "name", Usage: "name of the snapshot (default: the current time)"}},
			Flags: []cli.Flag{&cli.StringFlag{Name: "keep", Usage: "delete it after this time, like 12h, 30d or 8w (default: until someone deletes it)"},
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
					return errors.New("--lock needs --keep, to set how long")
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
			Name: "delete", Usage: "Delete a snapshot, and the files that only it still has",
			Arguments: []cli.Argument{arg("bucket", "the bucket"), arg("name", "the snapshot")},
			Flags:     []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask for confirmation"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				b, name := cmd.GetStringArg("bucket"), cmd.GetStringArg("name")
				if err := confirm(ctx, cmd, fmt.Sprintf("Permanently delete snapshot %s of bucket %s?", name, b)); err != nil {
					return err
				}
				return c.DeleteSnapshot(ctx, b, name)
			}),
		},
		{
			Name: "schedule", Usage: "Show or change the schedule for automatic snapshots",
			Description: "Each rule is how often to create a snapshot and how long to keep it, like 1h=2d, daily=30d or weekly=12w. New rules replace all existing ones, and \"none\" removes them. Without rules, the current schedule is shown.\n\n" +
				"Add \",lock\" to a rule, like daily=30d,lock, and nobody can delete its snapshots before their time is over, not even an admin. Existing locked snapshots can't be unlocked: removing the rule only stops new ones.\n\n" +
				"Snapshots are created on the hour or at midnight, by the clock of the active master. If several rules are due at once, one snapshot is created and kept for the longest time. Changes only apply to new snapshots.",
			Arguments: []cli.Argument{arg("bucket", "the bucket")},
			MaxArgs:   10,
			Flags:     []cli.Flag{&cli.StringFlag{Name: "folder", Usage: "name of the snapshot folder in the bucket, which must start with a dot (default: no change, .snapshots at first)"}},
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
