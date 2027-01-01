package main

import (
	"context"
	"fmt"
	"text/tabwriter"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/tree"
)

var removeCommand = &cli.Command{
	Name:  "remove",
	Usage: "Delete a folder and everything in it at once, however large it is",
	Description: "Deletes a file, or a folder with everything in it, without asking first. The folder is gone immediately, and the masters delete what was in it in the background. It can only be restored from a snapshot.\n\n" +
		"demo:old is the file or folder old in the bucket demo. On Linux you can also give a path in a SennitFS mount. Both need a key for the cluster, and file permissions are not checked.\n\n" +
		"It doesn't work for folders in buckets with object lock. Use rm -rf on a mount there.",
	Arguments: []cli.Argument{arg("path", "the file or folder, as BUCKET:PATH or a path in a mount")},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		s := cmd.GetStringArg("path")
		p, err := stored(s)
		if err != nil {
			return err
		}
		folder, err := tree.Remove(ctx, c, p)
		if err != nil {
			return err
		}
		if folder {
			fmt.Printf("deleted %s and everything in it. The space is freed in the background\n", s)
		} else {
			fmt.Printf("deleted %s\n", s)
		}
		return nil
	}),
}
