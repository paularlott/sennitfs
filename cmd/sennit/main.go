// Command sennit is clustered storage reached over S3, NFS and a mount. One
// binary has every part and the command line.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/command"
	"github.com/paularlott/sennit/internal/wire"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := &cli.Command{
		Name:        "sennit",
		Usage:       "Clustered storage over S3, NFS and a mount",
		Description: "clone, status, bucket, user, server and master ask a running cluster. For them, --config is any configuration of the cluster: its masters and cluster key are used. They can be given by --masters and --cluster-key-file instead.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Aliases: []string{"c"}, Usage: "configuration file", EnvVars: []string{"SENNIT_CONFIG"}, Global: true},
		},
		Commands: []*cli.Command{
			devCommand, runCommand, keyCommand, connecting(mountCommand),
			connecting(cloneCommand), connecting(statusCommand), connecting(bucketCommand), connecting(userCommand), connecting(serverCommand), connecting(masterCommand),
			cli.GenerateCompletionCommand(),
		},
	}
	command.Main(ctx, root)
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
