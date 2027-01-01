package main

import (
	"context"
	"strconv"
	"text/tabwriter"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

var repairCommand = &cli.Command{
	Name:        "repair",
	Usage:       "Find and recover files that can't be used after losing machines",
	Description: "As long as one copy is left, lost copies are repaired automatically. These commands are for when no copy is left.",
	Commands: []*cli.Command{
		{
			Name: "damaged", Usage: "List files that can't be read because part of their content isn't on any chunk server that is up",
			Flags: []cli.Flag{&cli.IntFlag{Name: "max", DefaultValue: 1000, Usage: "maximum number of files to list"}},
			Run:   damaged,
		},
		{
			Name: "give-up-journal", Usage: "Go back to the last saved state of a file whose latest changes are only on chunk servers that won't come back. \"sennit status\" lists such files",
			Arguments: []cli.Argument{arg("file", "the number of the file, from \"sennit status\"")},
			Flags:     []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask for confirmation"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				ino, err := strconv.ParseUint(cmd.GetStringArg("file"), 10, 64)
				if err != nil {
					return err
				}
				if err := confirm(ctx, cmd, "Use the file without its latest changes? They will be permanently lost."); err != nil {
					return err
				}
				return c.Do(ctx, "journal-give-up", &meta.GiveUpJournal{Ino: ino}, nil)
			}),
		},
	},
}
