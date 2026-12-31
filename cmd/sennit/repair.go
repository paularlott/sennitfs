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
	Usage:       "Find and free files that can't be used after machines were lost",
	Description: "Lost copies are made anew without any command, as long as one is left. This is for when none is.",
	Commands: []*cli.Command{
		{
			Name: "damaged", Usage: "List files that can't be read now, as no chunk server that is up has all of their content",
			Flags: []cli.Flag{&cli.IntFlag{Name: "max", DefaultValue: 1000, Usage: "files to list at most"}},
			Run:   damaged,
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
	},
}
