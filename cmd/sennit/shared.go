package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/wire"
)

// load reads the configuration that --config names or that is found, and what flags and the
// environment say instead.
func load(cmd *cli.Command) (*app.Config, error) {
	return app.LoadFor(cmd, cmd.GetString("config"))
}

// connecting adds the flags for reaching a cluster to a command, or to all in it.
func connecting(c *cli.Command) *cli.Command {
	if c.Run != nil {
		c.Flags = append(c.Flags, app.ConnectFlags()...)
	}
	for _, sub := range c.Commands {
		connecting(sub)
	}
	return c
}

// ask makes a command of what asks a running cluster. What fn writes is
// lined up in columns.
func ask(fn func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error) func(context.Context, *cli.Command) error {
	return func(ctx context.Context, cmd *cli.Command) error {
		conf, err := load(cmd)
		if err != nil {
			return err
		}
		remote, err := conf.Remote()
		if err != nil {
			return err
		}
		c := client.New(client.Config{Cluster: remote, Gateway: fmt.Sprintf("cli-%d-%d", os.Getpid(), time.Now().UnixNano()), Kind: "cli", Patience: 15 * time.Second})
		defer c.Close()
		w := tabwriter.NewWriter(os.Stdout, 0, 8, 2, ' ', 0)
		defer w.Flush()
		err = fn(ctx, cmd, c, w)
		if conf.StaleKey() {
			renew(conf, remote)
		}
		return err
	}
}

// renew brings the key file up to date that a command was run with, as nothing
// else may ever do that.
func renew(conf *app.Config, r *wire.Remote) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var u *app.UnsavedKey
	if _, err := conf.RenewKey(ctx, r); errors.As(err, &u) {
		fmt.Fprintf(os.Stderr, "sennit: warning: the cluster key is being changed, and this key file has to be brought up to date: %s\n", err)
	}
}

// confirm asks before something is done, unless --yes was given.
func confirm(ctx context.Context, cmd *cli.Command, question string) error {
	if cmd.GetBool("yes") {
		return nil
	}
	fmt.Fprint(os.Stderr, question+" [y/N] ")
	answer := make(chan string, 1)
	go func() {
		a, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			fmt.Fprintln(os.Stderr)
		}
		answer <- strings.ToLower(strings.TrimSpace(a))
	}()
	select {
	case a := <-answer:
		if a == "y" || a == "yes" {
			return nil
		}
	case <-ctx.Done(): // interrupted
		fmt.Fprintln(os.Stderr)
	}
	return errors.New("nothing was changed (use --yes to skip this question)")
}

func arg(name, usage string) cli.Argument {
	return &cli.StringArg{Name: name, Usage: usage, Required: true}
}

func owner() []cli.Flag {
	return []cli.Flag{
		&cli.Uint32Flag{Name: "uid", Usage: "owner"},
		&cli.Uint32Flag{Name: "gid", Usage: "group"},
	}
}

// mode is a flag for permissions, in octal as chmod takes them.
func mode(name, def, usage string) cli.Flag {
	return &cli.StringFlag{Name: name, DefaultValue: def, Usage: usage, ValidateFlag: func(cmd *cli.Command) error {
		if _, err := octal(cmd.GetString(name)); err != nil {
			return fmt.Errorf("--%s %q isn't a mode such as %s", name, cmd.GetString(name), def)
		}
		return nil
	}}
}

func octal(s string) (uint32, error) {
	v, err := strconv.ParseUint(s, 8, 12)
	return uint32(v), err
}
