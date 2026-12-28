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
	"regexp"
	"runtime/debug"
	"syscall"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/wire"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := &cli.Command{
		Name:        "sennit",
		Version:     version(),
		Usage:       "Clustered storage over S3, NFS and a mount",
		Description: "status, bucket, user and server ask a running cluster. For them, --config is any configuration of the cluster: its masters and cluster key are used.",
		Suggestions: true,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Aliases: []string{"c"}, Usage: "configuration file", EnvVars: []string{"SENNIT_CONFIG"}, Global: true},
		},
		Commands: []*cli.Command{
			devCommand, runCommand, keyCommand, mountCommand,
			statusCommand, bucketCommand, userCommand, serverCommand,
			cli.GenerateCompletionCommand(),
		},
	}
	if err := root.Execute(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "sennit:", err)
		if old := oneDash(os.Args[1:]); old != "" {
			fmt.Fprintf(os.Stderr, "Long flags take two dashes: -%s\n", old)
		}
		os.Exit(1)
	}
}

var longFlag = regexp.MustCompile(`^-[a-z][a-z0-9-]+(=|$)`)

// oneDash finds a long flag given with one dash, as they were at first.
func oneDash(args []string) string {
	for _, a := range args {
		if a == "--" {
			break
		}
		if longFlag.MatchString(a) {
			return a
		}
	}
	return ""
}

// version is made of the commit this was built from.
func version() string {
	if b, ok := debug.ReadBuildInfo(); ok && b.Main.Version != "" {
		return b.Main.Version
	}
	return "unknown"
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
	Name:  "run",
	Usage: "Run the roles that the configuration has",
	Flags: []cli.Flag{
		&cli.BoolFlag{Name: "recover-master", Usage: "this master's data was restored from a copy: catch up before taking part"},
		&cli.BoolFlag{Name: "trust-master-data", Usage: "take part with this master's data although it is known to be old. Acknowledged writes may be LOST"},
		&cli.BoolFlag{Name: "accept-new-disks", Usage: "a chunk server's disk was replaced by an empty one"},
	},
	Run: func(ctx context.Context, cmd *cli.Command) error {
		c, err := load(cmd)
		if err != nil {
			return err
		}
		f := app.Flags{RecoverMaster: cmd.GetBool("recover-master"), TrustData: cmd.GetBool("trust-master-data"), NewDisks: cmd.GetBool("accept-new-disks")}
		return app.Run(ctx, c, f, logger(os.Stderr, c.LogLevel))
	},
}
