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
		Usage: "SennitFS, a distributed filesystem with S3, NFS and a mount for Linux",
		Description: "To look at one: sennit dev starts a whole cluster on this machine.\n\n" +
			"All but dev, run, version and key cluster ask a running cluster. For them, --config is a configuration with its masters and a key for the role admin, or the cluster key. SENNIT_CONFIG names it for all commands. Without either it is sennit.toml in the current folder, or else in /etc/sennitfs. The masters and the key can be given by --masters and --key-file instead, and a user's token that may control the cluster will do as a key.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "config", Aliases: []string{"c"}, Usage: "configuration file", DefaultText: "sennit.toml here or in /etc/sennitfs", EnvVars: []string{"SENNIT_CONFIG"}, Global: true},
		},
		Commands: []*cli.Command{
			devCommand, runCommand, connecting(mountCommand), connecting(statusCommand),
			connecting(bucketCommand), connecting(snapshotCommand), connecting(cloneCommand), connecting(sendCommand), connecting(promoteCommand),
			connecting(userCommand), keyCommand,
			connecting(serverCommand), connecting(maintenanceCommand), connecting(masterCommand), connecting(repairCommand), connecting(alertCommand),
			versionCommand, cli.GenerateCompletionCommand(),
		},
	}
	withExamples(root, "")
	return root
}
