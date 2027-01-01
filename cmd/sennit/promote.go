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
	Usage: "Move archived files back to the disks for new files",
	Description: "In a bucket with --archive-copies, files that haven't been written to for a while move to other disks, even if they are still read. This moves a file, or everything in a folder, back and restarts the time. Writing to a file does the same for the parts that are written.\n\n" +
		"demo:site is the file or folder site in the bucket demo, and demo: is the whole bucket. The chunks are moved in the background, no faster than balance_mbps.",
	Arguments: []cli.Argument{arg("path", "the file or folder, as BUCKET:PATH")},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		p, err := explicit(cmd.GetStringArg("path"))
		if err != nil {
			return err
		}
		r, err := tree.Promote(ctx, c, p)
		if err != nil {
			return err
		}
		fmt.Printf("%s files marked as just written, %s chunks will move back\n", humanize.Comma(int64(r.Files)), humanize.Comma(int64(r.Chunks)))
		return nil
	}),
}
