package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/wire"
)

var keyCommand = &cli.Command{
	Name:  "key",
	Usage: "Make a new cluster key",
	Run: func(context.Context, *cli.Command) error {
		fmt.Println(wire.NewClusterKey())
		return nil
	},
}

var runCommand = &cli.Command{
	Name:        "run",
	Usage:       "Run the roles that the configuration has",
	Description: "Every setting but the secrets can be given in three ways. A flag goes before its environment variable, and that before the configuration file.\n\nWhich roles run is up to the file: a role runs when its section is there. An environment variable for another role does nothing, and a flag for one is an error.",
	Flags: append([]cli.Flag{
		&cli.BoolFlag{Name: "recover-master", Usage: "this master's data was restored from a copy: catch up before taking part"},
		&cli.BoolFlag{Name: "trust-master-data", Usage: "take part with this master's data although it is known to be old. Acknowledged writes may be LOST"},
		&cli.BoolFlag{Name: "accept-new-disks", Usage: "a chunk server's disk was replaced by an empty one"},
	}, app.RunFlags()...),
	Run: func(ctx context.Context, cmd *cli.Command) error {
		c, err := load(cmd)
		if err != nil {
			return err
		}
		f := app.Flags{RecoverMaster: cmd.GetBool("recover-master"), TrustData: cmd.GetBool("trust-master-data"), NewDisks: cmd.GetBool("accept-new-disks")}
		return app.Run(ctx, c, f, logger(os.Stderr, c.LogLevel))
	},
}

func logger(w io.Writer, level string) *slog.Logger {
	var l slog.Level
	if level != "" {
		if err := l.UnmarshalText([]byte(level)); err != nil {
			fmt.Fprintln(os.Stderr, "sennit: log_level:", err)
		}
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l}))
}
