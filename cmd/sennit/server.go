package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

var serverCommand = &cli.Command{
	Name:  "server",
	Usage: "Manage chunk servers and their disks",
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
			Name: "drain", Usage: "Move all chunks off a chunk server, or off one of its disks. \"sennit status\" shows the progress",
			Arguments: []cli.Argument{arg("name", "the chunk server"), &cli.StringArg{Name: "disk", Usage: "the folder of the disk, to drain only that one"}},
			Flags:     []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask for confirmation"}},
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
			Arguments: []cli.Argument{arg("name", "the chunk server"), &cli.StringArg{Name: "disk", Usage: "the folder of the disk, if only that one was drained"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.DrainDisk(ctx, cmd.GetStringArg("name"), cmd.GetStringArg("disk"), false)
			}),
		},
		{
			Name: "tag", Usage: "Add tags to a chunk server, or to one of its disks if you give its folder. Buckets use tags to choose disks",
			Arguments: []cli.Argument{arg("name", "the chunk server")},
			MinArgs:   1, MaxArgs: cli.UnlimitedArgs,
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				disk, tags, err := tagged(cmd)
				if err != nil {
					return err
				}
				return c.TagServer(ctx, &meta.TagServer{ID: cmd.GetStringArg("name"), Disk: disk, Add: tags})
			}),
		},
		{
			Name: "untag", Usage: "Remove tags from a chunk server, or from one of its disks",
			Arguments: []cli.Argument{arg("name", "the chunk server")},
			MinArgs:   1, MaxArgs: cli.UnlimitedArgs,
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				disk, tags, err := tagged(cmd)
				if err != nil {
					return err
				}
				return c.TagServer(ctx, &meta.TagServer{ID: cmd.GetStringArg("name"), Disk: disk, Remove: tags})
			}),
		},
		{
			Name: "balance", Usage: "Rebalance storage now, until all disks are equally full for their size. \"sennit status\" shows the progress",
			Flags: []cli.Flag{&cli.BoolFlag{Name: "stop", Usage: "stop a rebalance that was started with this command"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.Balance(ctx, !cmd.GetBool("stop"))
			}),
		},
		{
			Name: "forget", Usage: "Remove a chunk server that won't come back",
			Arguments: []cli.Argument{arg("name", "the chunk server")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.Do(ctx, "server-forget", &meta.ForgetServer{ID: cmd.GetStringArg("name")}, nil)
			}),
		},
	},
}

var maintenanceCommand = &cli.Command{
	Name: "maintenance", Usage: "Turn maintenance on or off. It pauses rebalancing and repair while you work on the cluster",
	Arguments: []cli.Argument{arg("state", "on or off")},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		switch cmd.GetStringArg("state") {
		case "on":
			return c.Maintenance(ctx, true)
		case "off":
			return c.Maintenance(ctx, false)
		}
		return errors.New("give on or off")
	}),
}

// tagged is what follows the name of a server: a folder perhaps, and tags. No tag
// has a slash in it.
func tagged(cmd *cli.Command) (disk string, tags []string, err error) {
	tags = cmd.GetArgs()
	if len(tags) > 0 && strings.Contains(tags[0], "/") {
		disk, tags = tags[0], tags[1:]
	}
	if len(tags) == 0 {
		return "", nil, errors.New("no tags given. For all disks: server tag node1 dc=mel rack=1. For one disk: server tag node1 /mnt/ssd1 ssd")
	}
	return disk, tags, nil
}

// drainQuestion says what would be emptied: with no folder given that is all of
// a server, which is easily not what was meant.
func drainQuestion(s *meta.Status, name, disk string) (string, error) {
	i := slices.IndexFunc(s.Servers, func(x meta.ServerStatus) bool { return x.ID == name })
	if i < 0 {
		return "", fmt.Errorf("there is no chunk server named %q", name)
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

// full says how full a disk is, with all that is on it: that is what is evened
// out, and other programs' files can be a part of it.
func full(d meta.DiskStatus) string {
	if d.Total == 0 {
		return "?"
	}
	return fmt.Sprintf("%.0f%%", float64(d.Total-min(d.Free, d.Total))/float64(d.Total)*100)
}

func servers(w *tabwriter.Writer, s *meta.Status) {
	fmt.Fprintln(w, "CHUNK SERVER\tMACHINE\tSTATE\tDISK\tFULL\tUSED\tFREE\tREADS/S\tWRITES/S\tCHUNKS\tTAGS")
	for _, x := range s.Servers {
		state := "up"
		if !x.Up {
			state = fmt.Sprintf("DOWN for %s", time.Duration(x.DownFor*1e9).Round(time.Second))
		}
		if x.Draining {
			state += ", draining"
		}
		if len(x.DiskStats) == 0 {
			fmt.Fprintf(w, "%s\t%s\t%s\t\t\t\t\t\t\t\t%s\n", x.ID, x.Machine, state, strings.Join(x.Tags, " "))
		}
		for _, d := range x.DiskStats {
			state, tags := state, strings.Join(x.TagsOf(d.ID), " ")
			if slices.Contains(x.DrainDisks, d.ID) {
				state += ", draining"
			}
			if d.Error != "" {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\tFAILED: %s\t\t\t\t\t\t%s\n", x.ID, x.Machine, state, d.Path, d.Error, tags)
				continue
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%.0f\t%.0f\t%d\t%s\n", x.ID, x.Machine, state, d.Path, full(d), humanize.IBytes(d.Used), humanize.IBytes(d.Free), d.Reads, d.Writes, d.Chunks, tags)
		}
	}
	var on, off []string
	for _, m := range s.Masters {
		if m.Second != "" {
			on = append(on, "master "+m.ID+" ("+m.Second+")")
		} else {
			off = append(off, "master "+m.ID)
		}
	}
	for _, x := range s.Servers {
		if x.Second != "" {
			on = append(on, "chunk server "+x.ID+" ("+x.Second+")")
		} else {
			off = append(off, "chunk server "+x.ID)
		}
	}
	if len(on) > 0 {
		fmt.Fprintf(w, "\nOn the storage network: %s\n", strings.Join(on, ", "))
		if len(off) > 0 {
			fmt.Fprintf(w, "Not on it: %s\n", strings.Join(off, ", "))
		}
	}
}
