package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/wire"
)

var masterCommand = &cli.Command{
	Name:  "master",
	Usage: "Manage the masters, and back up the metadata",
	Commands: append(changeMasters, []*cli.Command{
		{
			Name: "backup", Usage: "Back up the metadata of the running cluster to a file, or to chunk servers",
			Description: "The backup has all buckets, folders, file names, users and where chunks are stored, but not the content of files. The file is only written if the backup is complete, so you can run this from cron. It is taken from a master that isn't the active one, if possible.\n\nContent that is no longer used is deleted after a while (unused_time in [master], 10 minutes by default). If you restore an older backup, files that were changed or deleted after it was made will have lost their content. To prevent that, set unused_time to longer than the time between backups.",
			Arguments:   []cli.Argument{&cli.StringArg{Name: "file", Usage: "the file to write, not needed with --chunk-servers"}},
			Flags: []cli.Flag{
				&cli.IntFlag{Name: "keep", Usage: "how many backups to keep, including this one. Older ones are named FILE.1, FILE.2 and so on (default: 1, or 3 on chunk servers)"},
				&cli.BoolFlag{Name: "chunk-servers", Usage: "store the backup on up to 3 chunk servers, on different machines"},
				&cli.StringFlag{Name: "from", Usage: "take the backup from this master, whatever state it is in"},
			},
			Run: backup,
		},
		{
			Name: "rescue", Usage: "Start again from a metadata backup, only for when ALL masters are lost",
			Description: "Run this on one machine that will be a master, with its configuration, while no masters are running. Then start that master, and add others that have no data yet. All changes made after the backup are lost.",
			Arguments:   []cli.Argument{&cli.StringArg{Name: "file", Usage: "the backup file, not needed with --chunk-servers"}},
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "chunk-servers", Usage: "use the newest backup on these chunk servers, given as host:port and separated by commas"},
				&cli.BoolFlag{Name: "yes", Usage: "don't ask for confirmation"},
			},
			Run: rescue,
		},
		{
			Name: "promote", Usage: "Make this machine's master the only one, for when the others are lost",
			Description: "For when too few masters are left for one to be active, such as one of two. Stop SennitFS on this machine and run this with its configuration. Then start it again, and add other masters that have no data yet.\n\nFirst make sure that the other masters are switched off. This master has every confirmed change if it was one of two. If there were more, the last changes may be missing.",
			Flags:       []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask for confirmation"}},
			Run:         promoteMaster,
		},
	}...),
}

// changeMasters are those of "sennit master" that are about who the masters are.
var changeMasters = []*cli.Command{
	{
		Name: "list", Usage: "List the masters",
		Run: func(ctx context.Context, cmd *cli.Command) error {
			l, err := listMasters(ctx, cmd)
			if err != nil {
				return err
			}
			for _, m := range l {
				fmt.Printf("%s=%s\n", m.ID, m.Addr)
			}
			return nil
		},
	},
	{
		Name: "add", Usage: "Add a running master, or change the address of an existing one",
		Description: "Start the new master first. Its configuration needs a [master] section, a unique name, and the existing masters as its masters. It then waits to be added. If a master has moved, give its name with the new address.",
		Arguments:   []cli.Argument{arg("master", "the master, as name=host:port")},
		Run: func(ctx context.Context, cmd *cli.Command) error {
			id, addr, ok := strings.Cut(cmd.GetStringArg("master"), "=")
			if _, _, err := net.SplitHostPort(addr); !ok || id == "" || err != nil {
				return fmt.Errorf("%q must be name=host:port", cmd.GetStringArg("master"))
			}
			return change(ctx, cmd, &wire.ChangeMasters{Add: wire.Peer{ID: id, Addr: addr}})
		},
	},
	{
		Name: "remove", Usage: "Remove a master, even if it is permanently lost",
		Arguments: []cli.Argument{arg("name", "the master")},
		Flags:     []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask for confirmation"}},
		Run: func(ctx context.Context, cmd *cli.Command) error {
			name := cmd.GetStringArg("name")
			l, err := listMasters(ctx, cmd)
			if err != nil {
				return err
			}
			var left []string
			for _, m := range l {
				if m.ID != name {
					left = append(left, m.ID)
				}
			}
			q := fmt.Sprintf("Remove master %s? Remaining masters: %s.", name, strings.Join(left, ", "))
			switch len(left) {
			case len(l):
				return fmt.Errorf("there is no master named %q", name)
			case 0:
				return fmt.Errorf("%s is the only master", name)
			case 1:
				q += " Its disk will have the only copy of the metadata."
			case 2:
				q += " If one of these goes down, nothing can be written."
			}
			if err := confirm(ctx, cmd, q); err != nil {
				return err
			}
			return change(ctx, cmd, &wire.ChangeMasters{Remove: name})
		},
	},
}

func listMasters(ctx context.Context, cmd *cli.Command) ([]wire.Peer, error) {
	var l wire.MasterList
	err := masters(ctx, cmd, func(r *wire.Remote) (bool, error) {
		err := r.Ask(ctx, "/master/masters", struct{}{}, &l)
		return err == nil && len(l.Masters) > 0, err
	})
	return l.Masters, err
}

// change asks until it is done: a new master may have much to copy, and an
// active one that is to go hands over first.
func change(ctx context.Context, cmd *cli.Command, c *wire.ChangeMasters) error {
	told := time.Now()
	return masters(ctx, cmd, func(r *wire.Remote) (bool, error) {
		var x wire.ChangedMasters
		err := r.Ask(ctx, "/master/change", c, &x)
		if err == nil && !x.Done && time.Since(told) > 5*time.Second {
			told = time.Now()
			fmt.Printf("%s is catching up, %d changes behind\n", c.Add.ID, x.Behind)
		}
		return x.Done, err
	})
}

// masters calls fn until it is done, or masters have failed to answer for a
// minute.
func masters(ctx context.Context, cmd *cli.Command, fn func(*wire.Remote) (done bool, err error)) error {
	conf, err := load(cmd)
	if err != nil {
		return err
	}
	remote, err := conf.Remote()
	if err != nil {
		return err
	}
	for since := time.Now(); ; {
		done, err := fn(remote)
		var e *meta.Error
		switch {
		case done:
			return nil
		case err == nil:
			since = time.Now()
		case errors.As(err, &e) && e.Code != meta.NotActive && e.Code != meta.Unavailable, ctx.Err() != nil:
			return err
		case time.Since(since) > time.Minute:
			return err
		}
		select {
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// knownMasters are those there are as far as any master says, and else those of
// the configuration.
func knownMasters(ctx context.Context, conf *app.Config, r *wire.Remote) ([]wire.Peer, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var l wire.MasterList
	for range len(conf.Masters) + 1 {
		if r.Ask(ctx, "/master/masters", struct{}{}, &l) == nil && len(l.Masters) > 0 {
			return l.Masters, nil
		}
	}
	return conf.Peers()
}

// statuses asks all masters how they are. Those that don't answer are left out.
func statuses(ctx context.Context, call *wire.Caller, peers []wire.Peer) map[string]mlog.Status {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out := map[string]mlog.Status{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Go(func() {
			var s mlog.Status
			err := call.Call(ctx, p.Addr, "/master/ping", struct{}{}, &s)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				out[p.ID] = s
			} else if meta.CodeOf(err) == meta.Denied {
				fmt.Fprintf(os.Stderr, "sennit: master %s: %v\n", p.ID, err)
			}
		})
	}
	wg.Wait()
	return out
}
