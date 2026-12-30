package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/wire"
)

// changeMasters are those of "sennit master" that are about who the masters are.
var changeMasters = []*cli.Command{
	{
		Name: "list", Usage: "List the masters",
		Run: func(ctx context.Context, cmd *cli.Command) error {
			var l wire.MasterList
			if err := masters(ctx, cmd, func(r *wire.Remote) (bool, error) {
				err := r.Ask(ctx, "/master/masters", struct{}{}, &l)
				return err == nil && len(l.Masters) > 0, err
			}); err != nil {
				return err
			}
			for _, m := range l.Masters {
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
		Run: func(ctx context.Context, cmd *cli.Command) error {
			return change(ctx, cmd, &wire.ChangeMasters{Remove: cmd.GetStringArg("name")})
		},
	},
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
