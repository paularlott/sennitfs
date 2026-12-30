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

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/mlog"
	"github.com/paularlott/sennit/internal/wire"
)

var masterCommand = &cli.Command{
	Name:  "master",
	Usage: "Add and remove masters, copy the metadata, and start again from a copy when all masters are lost",
	Commands: append(changeMasters, []*cli.Command{
		{
			Name: "backup", Usage: "Copy the metadata of the running cluster to a file, or to chunk servers",
			Description: "The file has buckets, folders, files, S3 users and where chunks are, but no content of files. It is there whole or not at all, so this can be run by cron. It is taken from a master that isn't the active one, if there is one.\n\nContent that nothing uses any more is deleted after a while (unused_time in [master], 10 minutes unless set). A copy older than that has files whose content is gone: those that were changed or deleted since. Set unused_time to more than the time between copies to prevent that.",
			Arguments:   []cli.Argument{&cli.StringArg{Name: "file", Usage: "the file to write; not needed with --chunk-servers"}},
			Flags: []cli.Flag{
				&cli.IntFlag{Name: "keep", Usage: "how many copies to keep, with this one: the ones before are FILE.1, FILE.2 and so on (default: 1, and 3 on chunk servers)"},
				&cli.BoolFlag{Name: "chunk-servers", Usage: "put it on the disks of up to 3 chunk servers, on different machines"},
				&cli.StringFlag{Name: "from", Usage: "the master to take it from, whatever state it is in"},
			},
			Run: backup,
		},
		{
			Name: "rescue", Usage: "Make this machine the first master again from a copy, when ALL masters are lost",
			Description: "Run it on one machine that is to be a master, with its configuration, while no master runs. Then start this master, which is the only one, and add others that have no data. What was done after the copy was made is lost.",
			Arguments:   []cli.Argument{&cli.StringArg{Name: "file", Usage: "the copy; not needed with --chunk-servers"}},
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "chunk-servers", Usage: "take the newest copy on these chunk servers, as host:port, by comma"},
				&cli.BoolFlag{Name: "yes", Usage: "don't ask"},
			},
			Run: rescue,
		},
		{
			Name: "damaged", Usage: "List files that can't be read now, as no chunk server that is up has all of their content",
			Flags: []cli.Flag{&cli.IntFlag{Name: "max", DefaultValue: 1000, Usage: "files to list at most"}},
			Run:   damaged,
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
		Name: "add", Usage: "Add a master, which has to be running, or say where one is now",
		Description: "Start the new one first: with a [master] section, a name of its own, and in its masters those there are. It then waits to be added. For a master that moved, give its name with the new address.",
		Arguments:   []cli.Argument{arg("master", "the new one as name=host:port")},
		Run: func(ctx context.Context, cmd *cli.Command) error {
			id, addr, ok := strings.Cut(cmd.GetStringArg("master"), "=")
			if _, _, err := net.SplitHostPort(addr); !ok || id == "" || err != nil {
				return fmt.Errorf("%q isn't name=host:port", cmd.GetStringArg("master"))
			}
			return change(ctx, cmd, &wire.ChangeMasters{Add: wire.Peer{ID: id, Addr: addr}})
		},
	},
	{
		Name: "remove", Usage: "Remove a master, also one that is gone for good",
		Arguments: []cli.Argument{arg("name", "the master")},
		Flags:     []cli.Flag{&cli.BoolFlag{Name: "yes", Usage: "don't ask"}},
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
			q := fmt.Sprintf("Remove master %s? What remains: %s.", name, strings.Join(left, ", "))
			switch len(left) {
			case len(l):
				return fmt.Errorf("no master is called %q", name)
			case 0:
				return fmt.Errorf("%s is the only master", name)
			case 1:
				q += " Its disk will have the only copy of the metadata."
			case 2:
				q += " Nothing can be written while one of these is down."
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
