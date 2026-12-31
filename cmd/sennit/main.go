// Command sennit is clustered storage reached over S3, NFS and a mount. One
// binary has every part and the command line.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/command"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := &cli.Command{
		Name:        "sennit",
		Usage:       "SennitFS, a distributed filesystem with S3, NFS and a mount for Linux",
		Description: "clone, status, bucket, user, key, server and master ask a running cluster. For them, --config is a configuration with its masters and a key for the role admin, or the cluster key. They can be given by --masters and --key-file instead.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Aliases: []string{"c"}, Usage: "configuration file", EnvVars: []string{"SENNIT_CONFIG"}, Global: true},
		},
		Commands: []*cli.Command{
			devCommand, runCommand, keyCommand, connecting(mountCommand),
			connecting(cloneCommand), connecting(promoteCommand), connecting(statusCommand), connecting(bucketCommand), connecting(userCommand), connecting(serverCommand), connecting(masterCommand),
			cli.GenerateCompletionCommand(),
		},
	}
	command.Main(ctx, root)
}
