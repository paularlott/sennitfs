package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/nfs"
	"github.com/paularlott/sennit/internal/timing"
)

var mountCommand = &cli.Command{
	Name:        "mount",
	Usage:       "Mount the storage on this machine, on Linux as root",
	Description: "It runs until it is stopped or the folder is unmounted. Of the configuration only the masters and the cluster key are used.",
	Arguments:   []cli.Argument{arg("folder", "where to mount")},
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "path", Usage: "a bucket, or a folder in one; all buckets unless given"},
		&cli.IntFlag{Name: "remember", DefaultValue: 2_000_000, Usage: "how many files' and names' metadata to keep in memory at most"},
		&cli.BoolFlag{Name: "sync", Usage: "making and closing a new file always waits until the cluster has it"},
	},
	Run: mount,
}

// mount mounts the storage on this machine until ctx ends or it is unmounted.
func mount(ctx context.Context, cmd *cli.Command) error {
	at, err := filepath.Abs(cmd.GetStringArg("folder"))
	if err != nil {
		return err
	}
	c, err := load(cmd)
	if err != nil {
		return err
	}
	what := strings.Trim(cmd.GetString("path"), "/")
	remote, err := c.Remote()
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	log := logger(os.Stderr, c.LogLevel).With("mount", at)
	x, cl, err := nfs.StartMount(client.Config{Cluster: remote, Gateway: host + ":" + at, Kind: "mount", Logger: log, Remember: cmd.GetInt("remember")},
		nfs.MountOptions{At: at, Path: what, Logger: log, Sync: cmd.GetBool("sync")})
	if err != nil {
		return fmt.Errorf("%s can't be mounted: %w", at, err)
	}
	defer cl.Close()
	if f := os.Getenv("SENNIT_TIMES"); f != "" { // SIGUSR1 writes there what took how long
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGUSR1)
		go func() {
			for range sig {
				os.WriteFile(f, []byte(timing.Table()), 0600)
				timing.Reset()
			}
		}()
	}
	log.Info("mounted", "path", "/"+what)
	gone := make(chan struct{})
	go func() { x.Wait(); close(gone) }()
	select {
	case <-ctx.Done():
	case <-gone:
	}
	if err := x.Close(); err != nil {
		return fmt.Errorf("not everything written could be saved: %w", err)
	}
	return nil
}
