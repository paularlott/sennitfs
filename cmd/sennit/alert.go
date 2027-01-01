package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/wire"
)

var alertCommand = &cli.Command{
	Name:  "alert",
	Usage: "Test the alerts by email and webhook",
	Commands: []*cli.Command{
		{
			Name: "test", Usage: "Send a test message by every configured way (email and webhook)",
			Description: "The active master sends it, just as it sends real alerts. Any master can become the active one, so use --all to test them all. To see current problems, use \"sennit status\".",
			Flags:       []cli.Flag{&cli.BoolFlag{Name: "all", Usage: "send from every master, not only the active one"}},
			Run:         testAlerts,
		},
	},
}

func testAlerts(ctx context.Context, cmd *cli.Command) error {
	conf, err := load(cmd)
	if err != nil {
		return err
	}
	remote, err := conf.Remote()
	if err != nil {
		return err
	}
	peers, err := knownMasters(ctx, conf, remote)
	if err != nil {
		return err
	}
	if !cmd.GetBool("all") {
		var active []wire.Peer
		for id, s := range statuses(ctx, remote.Caller, peers) {
			for _, p := range peers {
				if p.ID == id && s.Mode == "active" {
					active = append(active, p)
				}
			}
		}
		if len(active) == 0 {
			return errors.New("no active master is responding")
		}
		peers = active[:1]
	}
	failed := false
	for _, p := range peers {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		var r wire.AlertTested
		err := remote.Caller.Call(ctx, p.Addr, "/master/alert-test", struct{}{}, &r)
		cancel()
		if err != nil {
			fmt.Printf("%s: %v\n", p.ID, err)
			failed = true
			continue
		}
		if len(r.Ways) == 0 {
			fmt.Printf("%s: not configured to send alerts: there is no email or webhook in [alerts]\n", p.ID)
			failed = true
		}
		for _, w := range r.Ways {
			if w.Error != "" {
				fmt.Printf("%s: %s FAILED: %s\n", p.ID, w.Name, w.Error)
				failed = true
			} else {
				fmt.Printf("%s: %s sent\n", p.ID, w.Name)
			}
		}
	}
	if failed {
		return errors.New("some messages could not be sent")
	}
	return nil
}
