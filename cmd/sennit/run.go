package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
)

var runCommand = &cli.Command{
	Name:        "run",
	Usage:       "Run the server roles in the configuration",
	Description: "You can give every setting except secrets as a flag, as an environment variable or in the configuration file. A flag overrides the environment variable, which overrides the file.\n\nThe file decides which roles run: each role that has a section is started. Environment variables for other roles are ignored, and flags for them are an error.",
	Flags: append([]cli.Flag{
		&cli.BoolFlag{Name: "recover-master", Usage: "use this if the master's data was restored from a copy: it catches up with the others before taking part"},
		&cli.BoolFlag{Name: "trust-master-data", Usage: "let this master take part even though its data is known to be old. Confirmed writes may be LOST"},
		&cli.BoolFlag{Name: "accept-new-disks", Usage: "use this if a chunk server's disk was replaced with an empty one"},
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
