// Command sennit is clustered storage reached over S3, NFS and a mount. One
// binary has every part and the command line.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/command"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	command.Main(ctx, newRoot())
}

func newRoot() *cli.Command {
	root := &cli.Command{
		Name:  "sennit",
		Usage: "SennitFS, a distributed filesystem with S3, NFS and Linux mounts",
		Description: "To try SennitFS, \"sennit dev\" starts a whole cluster on this machine.\n\n" +
			"Most commands connect to a running cluster. They need a configuration file with the cluster's masters, and either a key with the role admin or the cluster key. Give the file with --config or SENNIT_CONFIG. Otherwise sennit.toml in the current folder is used, or else /etc/sennitfs/sennit.toml. You can also give --masters and --key-file instead, where the key file can be the token of a user who is allowed to manage the cluster (--control).",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Aliases: []string{"c"}, Usage: "configuration file", DefaultText: "sennit.toml in the current folder or in /etc/sennitfs", EnvVars: []string{"SENNIT_CONFIG"}, Global: true},
		},
		Commands: []*cli.Command{
			devCommand, runCommand, connecting(mountCommand), connecting(statusCommand),
			connecting(bucketCommand), connecting(snapshotCommand), connecting(cloneCommand), connecting(sendCommand), connecting(receiveCommand), connecting(removeCommand), connecting(promoteCommand),
			connecting(userCommand), keyCommand,
			connecting(serverCommand), connecting(maintenanceCommand), connecting(masterCommand), connecting(repairCommand), connecting(alertCommand),
			versionCommand, cli.GenerateCompletionCommand(),
		},
	}
	withExamples(root, "")
	return root
}
