package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/policy"
)

var policyCommand = &cli.Command{
	Name: "policy", Usage: "Show or change the S3 bucket policy, which gives others access over S3 or denies it",
	Arguments: []cli.Argument{arg("name", "the bucket")},
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "set", Usage: "file with the new policy, or - for standard input"},
		&cli.BoolFlag{Name: "clear", Usage: "remove the policy"},
	},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		name, file := cmd.GetStringArg("name"), cmd.GetString("set")
		switch {
		case file != "" && cmd.GetBool("clear"):
			return errors.New("give --set or --clear, not both")
		case cmd.GetBool("clear"):
			_, err := c.SetPolicy(ctx, name, "")
			return err
		case file != "":
			var in io.Reader = os.Stdin
			if file != "-" {
				f, err := os.Open(file)
				if err != nil {
					return err
				}
				defer f.Close()
				in = f
			}
			text, err := io.ReadAll(io.LimitReader(in, policy.MaxSize+1))
			if err != nil {
				return err
			}
			if strings.TrimSpace(string(text)) == "" {
				return errors.New("the file is empty. To remove the policy, use --clear")
			}
			_, err = c.SetPolicy(ctx, name, string(text))
			return err
		}
		p, err := c.Policy(ctx, name)
		if err != nil {
			return err
		}
		if p.Text == "" {
			fmt.Fprintln(os.Stderr, "no policy: only users with a right to the bucket can use it")
			return nil
		}
		fmt.Println(strings.TrimRight(p.Text, "\n"))
		return nil
	}),
}
