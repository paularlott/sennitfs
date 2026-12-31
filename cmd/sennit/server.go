package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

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
			Name: "tag", Usage: "Give a chunk server tags, or one of its disks if its folder is named: rules for copies choose disks by them",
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
			Name: "untag", Usage: "Take tags from a chunk server or one of its disks",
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
			Name: "balance", Usage: "Move chunks now until all disks are equally full for their size, also when they are nearly so: status shows how far it is",
			Flags: []cli.Flag{&cli.BoolFlag{Name: "stop", Usage: "stop what was started with this"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.Balance(ctx, !cmd.GetBool("stop"))
			}),
		},
		{
			Name: "give-up-journal", Usage: "Use a file as it was last saved, when its last changes are only on chunk servers that won't come back: status names such files",
			Arguments: []cli.Argument{arg("file", "its number, as status shows it")},
			Flags:     []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				ino, err := strconv.ParseUint(cmd.GetStringArg("file"), 10, 64)
				if err != nil {
					return err
				}
				if err := confirm(ctx, cmd, "Use the file without its last changes? They are lost for good then."); err != nil {
					return err
				}
				return c.Do(ctx, "journal-give-up", &meta.GiveUpJournal{Ino: ino}, nil)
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

// tagged is what follows the name of a server: a folder perhaps, and tags. No tag
// has a slash in it.
func tagged(cmd *cli.Command) (disk string, tags []string, err error) {
	tags = cmd.GetArgs()
	if len(tags) > 0 && strings.Contains(tags[0], "/") {
		disk, tags = tags[0], tags[1:]
	}
	if len(tags) == 0 {
		return "", nil, errors.New("which tags? For all disks: server tag node1 dc=mel rack=1. For one: server tag node1 /mnt/ssd1 ssd")
	}
	return disk, tags, nil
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
