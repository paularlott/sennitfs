package main

import (
	"context"
	"fmt"
	"text/tabwriter"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/tree"
)

var promoteCommand = &cli.Command{
	Name:  "promote",
	Usage: "Bring archived files back to where new ones go",
	Description: "In a bucket with --archive-copies, what wasn't written for a while moves to other disks, whether it is read or not. This brings a file back, or all in a folder, and starts the time anew. Writing a file does the same for what is written of it.\n\n" +
		"demo:site is the folder or file site in the bucket demo, and demo: all of it. The chunks are moved in the background, no faster than balance_mbps.",
	Arguments: []cli.Argument{arg("path", "the file or folder, as BUCKET:PATH")},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		p, err := stored(cmd.GetStringArg("path"))
		if err != nil {
			return err
		}
		r, err := tree.Promote(ctx, c, p)
		if err != nil {
			return err
		}
		fmt.Printf("%s files count as written now, %s chunks go back\n", humanize.Comma(int64(r.Files)), humanize.Comma(int64(r.Chunks)))
		return nil
	}),
}
