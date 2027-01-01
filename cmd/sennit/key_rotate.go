package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

var rotateCommand = &cli.Command{
	Name:  "rotate",
	Usage: "Change the cluster key of a running cluster, in two steps",
	Description: "The first step adds a new key to the cluster key file on this machine, above the old one. Copy that file to every other machine that has the cluster key, " +
		"and restart them one at a time. The cluster keeps working. All other parts and tokens switch to the new key automatically. \"sennit status\" shows what is still missing. " +
		"The second step, --finish, removes the old key from the file. Copy the file to the other machines and restart them one at a time again. After that the old key no longer works.",
	Flags: []cli.Flag{
		&cli.BoolFlag{Name: "finish", Usage: "remove the old key from the file"},
		&cli.BoolFlag{Name: "force", Usage: "with --finish: continue even if some parts would lose access. \"sennit status\" lists them"},
	},
	Run: ask(rotate),
}

func rotate(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
	conf, err := load(cmd)
	if err != nil {
		return err
	}
	ring, err := conf.Keys()
	if err != nil {
		return err
	}
	path := conf.KeyPath()
	if path == "" {
		return errors.New("the cluster key is in the configuration itself: move it to a file, and set cluster_key_file to that file")
	}
	s, err := c.Status(ctx)
	if err != nil {
		return err
	}
	if cmd.GetBool("finish") {
		return rotateEnd(cmd, path, ring, s)
	}
	switch {
	case len(ring) > 1:
		return fmt.Errorf("%s has a new cluster key already. \"sennit status\" shows what is left to do before \"sennit key rotate --finish\"", path)
	case s.KeyChange != nil || len(s.ClusterKeys) == 1 && s.ClusterKeys[0] != ring[0].ID():
		return errors.New("the cluster key is being changed already: copy the cluster key file from a machine that has the new one")
	case len(s.Behind) > 0:
		return errors.New("all masters and chunk servers must be running the same version. These are not: " + strings.Join(s.Behind, ", "))
	}
	if err := app.Replace(path, []byte(wire.Ring{wire.NewClusterKey(), ring[0]}.String())); err != nil {
		return err
	}
	fmt.Printf("%s now has a new cluster key, with the old one below it.\n\n", path)
	fmt.Printf("1. Copy that file over the cluster key file on every other machine that has one: %s.\n", strings.Join(holders(s), ", "))
	fmt.Println("2. Restart SennitFS on all these machines, one at a time. Each time, wait until \"sennit status\" shows the machine is up again.")
	fmt.Println("3. When \"sennit status\" says you can remove the old key, run: sennit key rotate --finish")
	return nil
}

// holders are those that are known to have the cluster key.
func holders(s *meta.Status) (l []string) {
	for _, m := range s.Masters {
		l = append(l, m.ID)
	}
	for _, m := range s.Members {
		if m.InGossip && m.State == "Alive" && !slices.Contains(l, m.ID) {
			l = append(l, m.ID)
		}
	}
	return l
}

func rotateEnd(cmd *cli.Command, path string, ring wire.Ring, s *meta.Status) error {
	if len(ring) == 1 {
		return fmt.Errorf("%s has only one key: there is nothing to finish", path)
	}
	// Elsewhere it may be done already. Then only this machine is left.
	if s.KeyChange == nil && !slices.Equal(s.ClusterKeys, []string{ring[0].ID()}) {
		return errors.New("the active master doesn't have the new key yet: give it the cluster key file and restart it")
	}
	if k := s.KeyChange; k != nil && !k.Done() {
		l := strings.Join(k.Left(), "\n  ")
		if !cmd.GetBool("force") {
			return errors.New("the old key can't be removed yet:\n  " + l)
		}
		fmt.Fprintln(os.Stderr, "Continuing although not everything is ready:\n  "+l)
	}
	old := path + ".old"
	if err := os.WriteFile(old, []byte(ring.Old().String()+"\n"), 0o600); err != nil {
		return err
	}
	if err := app.Replace(path, []byte(ring[0].String()+"\n")); err != nil {
		return err
	}
	fmt.Printf("%s now has only the new cluster key.\n\n", path)
	fmt.Printf("1. Copy that file to every other machine that has the cluster key: %s.\n", strings.Join(holders(s), ", "))
	fmt.Println("2. Restart SennitFS on all these machines, one at a time. After that the old key no longer works.")
	fmt.Printf("3. The old key is in %s. You only need it to rescue the cluster from a metadata backup made before today: in that case, add it below the new key in the cluster key file. Once you have made a new backup with \"sennit master backup\", delete the old key.\n", old)
	return nil
}

var renewCommand = &cli.Command{
	Name:  "renew",
	Usage: "Update a key file after the cluster key was changed",
	Description: "Running parts do this automatically. Use this for a part that isn't running, or that can't write to its key file. Give its configuration, or --masters and --key-file. " +
		"The key itself and its rights stay the same.",
	Run: func(ctx context.Context, cmd *cli.Command) error {
		conf, err := load(cmd)
		if err != nil {
			return err
		}
		remote, err := conf.Remote()
		if err != nil {
			return err
		}
		taken, err := conf.RenewKey(ctx, remote)
		if err != nil {
			return err
		}
		if taken {
			fmt.Println("The key file now works with the new cluster key.")
		} else {
			fmt.Println("The key file is already up to date.")
		}
		return nil
	},
}
