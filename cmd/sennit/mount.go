package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/nfs"
	"github.com/paularlott/sennit/internal/timing"
)

// mount mounts the storage on this machine until ctx ends or it is unmounted.
func mount(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mount", flag.ExitOnError)
	path := fs.String("config", os.Getenv("SENNIT_CONFIG"), "configuration `file`; its masters and cluster key are used")
	what := fs.String("path", "", "a `bucket`, or a folder in one (all buckets)")
	remember := fs.Int("remember", 500_000, "how many files' and names' metadata to keep in memory")
	sync := fs.Bool("sync", false, "making and closing a new file always waits until the cluster has it")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("which folder to mount at?")
	}
	at, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		return err
	}
	c, err := app.Load(*path)
	if err != nil {
		return err
	}
	remote, err := c.Remote()
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	log := logger(os.Stderr, c.LogLevel).With("mount", at)
	var m atomic.Pointer[nfs.Mount]
	conf := client.Config{Cluster: remote, Gateway: host + ":" + at, Kind: "mount", Logger: log, Remember: *remember,
		OnSessionLost: func() {
			if m := m.Load(); m != nil {
				m.SessionLost()
			}
		},
		OnTouched: func(k meta.KeyKind, ino uint64, name string) {
			if m := m.Load(); m != nil {
				m.Touched(k, ino, name)
			}
		},
		OnForgot: func() {
			if m := m.Load(); m != nil {
				m.Forgot()
			}
		}}
	if !*sync {
		conf.Settle = func(ctx context.Context, ino uint64) error {
			if m := m.Load(); m != nil {
				return m.Settle(ctx, ino)
			}
			return nil
		}
	}
	cl := client.New(conf)
	defer cl.Close()
	x, err := nfs.NewMount(cl, nfs.MountOptions{At: at, Path: strings.Trim(*what, "/"), Logger: log})
	if err != nil {
		return fmt.Errorf("%s can't be mounted: %w", at, err)
	}
	m.Store(x)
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
	log.Info("mounted", "path", "/"+*what)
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
