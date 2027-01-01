package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/nfs"
	"github.com/paularlott/sennitfs/internal/timing"
)

var mountCommand = &cli.Command{
	Name:        "mount",
	Usage:       "Mount buckets as a folder on this machine (Linux, as root)",
	Description: "Runs until you stop it or unmount the folder. Only the masters and the key are used from the configuration. The key must be a user's token, or a key with the role mount.",
	Arguments:   []cli.Argument{arg("folder", "where to mount")},
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "path", Usage: "the bucket to mount, or a folder in a bucket (default: all buckets)"},
		&cli.IntFlag{Name: "meta-cache-min-mb", DefaultValue: 256, EnvVars: []string{"SENNIT_MOUNT_META_CACHE_MIN_MB"}, Usage: "MB of metadata that always stays in the memory cache, even if it isn't used"},
		&cli.IntFlag{Name: "meta-cache-max-mb", DefaultValue: 512, EnvVars: []string{"SENNIT_MOUNT_META_CACHE_MAX_MB"}, Usage: "maximum MB of metadata to cache in memory, 0 to turn this off"},
		&cli.DurationFlag{Name: "meta-cache-age", DefaultValue: 30 * time.Minute, EnvVars: []string{"SENNIT_MOUNT_META_CACHE_AGE"}, Usage: "drop metadata above the minimum, and file content, from memory when not used for this long"},
		&cli.IntFlag{Name: "content-cache-mb", EnvVars: []string{"SENNIT_MOUNT_CONTENT_CACHE_MB"}, Usage: "MB of file content to cache in memory, in addition to the kernel's cache (default: 128, or 32 with --disk-cache)"},
		&cli.StringFlag{Name: "disk-cache", EnvVars: []string{"SENNIT_MOUNT_DISK_CACHE"}, Usage: "folder on this machine to cache more file content in, with a maximum size: /var/cache/sennitfs=10GB. Several mounts can share it"},
		&cli.StringFlag{Name: "compression", DefaultValue: "s2", EnvVars: []string{"SENNIT_MOUNT_COMPRESSION"}, Usage: "compress stored data where that saves space: s2 or off"},
		&cli.DurationFlag{Name: "keep-locks", DefaultValue: 10 * time.Second, EnvVars: []string{"SENNIT_MOUNT_KEEP_LOCKS"}, Usage: "for files that are locked often, as SQLite does, handle the locks on this machine until another machine needs them, or until they aren't used for this long. 0 always asks the masters"},
		&cli.BoolFlag{Name: "no-journals", EnvVars: []string{"SENNIT_MOUNT_NO_JOURNALS"}, Usage: "don't use journals for files with many small synced writes, such as databases. Each write then goes through the masters"},
		&cli.BoolFlag{Name: "sync", Usage: "always wait for the cluster when creating and closing a new file"},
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
	least, most := int64(cmd.GetInt("meta-cache-min-mb")), int64(cmd.GetInt("meta-cache-max-mb"))
	if most > 0 && most < least {
		return errors.New("--meta-cache-max-mb can't be less than --meta-cache-min-mb")
	}
	content := cmd.GetInt("content-cache-mb")
	if content != 0 && content < 16 {
		return errors.New("--content-cache-mb can't be less than 16")
	}
	disk := cmd.GetString("disk-cache")
	if disk != "" {
		folder, _, err := client.ParseCache(disk)
		if err != nil {
			return err
		}
		if folder, err = filepath.Abs(folder); err != nil {
			return err
		}
		if x, err := filepath.Rel(at, folder); err == nil && x != ".." && !strings.HasPrefix(x, "../") {
			return errors.New("the --disk-cache folder can't be inside the mount")
		}
		disk = folder + disk[strings.LastIndexByte(disk, '='):]
	}
	plain, err := app.Plain(cmd.GetString("compression"))
	if err != nil {
		return err
	}
	what := strings.Trim(cmd.GetString("path"), "/")
	remote, err := c.Remote()
	if err != nil {
		return err
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50) // most of its memory is metadata: a quarter less in all
	}
	host, _ := os.Hostname()
	log := logger(os.Stderr, c.LogLevel).With("mount", at)
	if err := remote.Reach(ctx, func(err error) { log.Warn("waiting for a master", "error", err) }); err != nil {
		if ctx.Err() != nil {
			return nil // stopped
		}
		return err
	}
	x, cl, err := nfs.StartMount(client.Config{Cluster: remote, Gateway: host + ":" + at, Kind: "mount", Logger: log,
		Remember: most << 20, RememberMin: least << 20, RememberAge: cmd.GetDuration("meta-cache-age"), CacheBytes: int64(content) << 20, DiskCache: disk, Plain: plain, KeepLocks: cmd.GetDuration("keep-locks")},
		nfs.MountOptions{At: at, Path: what, Logger: log, Sync: cmd.GetBool("sync"), Journals: !cmd.GetBool("no-journals")})
	if err != nil {
		return fmt.Errorf("%s can't be mounted: %w", at, err)
	}
	defer cl.Close()
	if c.OwnKey() {
		go cl.Stay(ctx)
		go c.KeepKey(ctx, remote, log)
	}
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
	if s := os.Getenv("NOTIFY_SOCKET"); s != "" { // of systemd, which then starts what needs the files
		if n, err := net.Dial("unixgram", s); err == nil {
			n.Write([]byte("READY=1"))
			n.Close()
		}
	}
	gone := make(chan struct{})
	go func() { x.Wait(); close(gone) }()
	select {
	case <-ctx.Done():
	case <-gone:
	}
	if err := x.Close(); err != nil {
		return fmt.Errorf("some written data could not be saved: %w", err)
	}
	return nil
}
