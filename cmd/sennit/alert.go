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
	Usage: "Email and webhook messages about problems",
	Commands: []*cli.Command{
		{
			Name: "test", Usage: "Send a test message in every way that is configured",
			Description: "The active master sends it, as it does when something is wrong. With --all each master does: any of them may be the active one some day. What is wrong now is shown by \"sennit status\".",
			Flags:       []cli.Flag{&cli.BoolFlag{Name: "all", Usage: "from each master, not only the active one"}},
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
			return errors.New("no active master answers")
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
			fmt.Printf("%s: tells nobody, its configuration has no email or webhook in [alerts]\n", p.ID)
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
		return errors.New("not every message was sent")
	}
	return nil
}
