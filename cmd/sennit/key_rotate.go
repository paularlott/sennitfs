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
	Usage: "Give the running cluster another cluster key, in two steps",
	Description: "The first step puts a new key into the cluster key file of this machine, above the old one. Give that file to every other machine with the cluster key, " +
		"and restart each in turn: nothing stops meanwhile. All other parts and tokens take the new key by themselves. \"sennit status\" says who is missing. " +
		"The second step, --finish, takes the old key out of the file. Then give that file to the others and restart each in turn again. From then on the old key opens nothing.",
	Flags: []cli.Flag{
		&cli.BoolFlag{Name: "finish", Usage: "take the old key out of the file"},
		&cli.BoolFlag{Name: "force", Usage: "with --finish: even if that shuts out some, which \"sennit status\" names"},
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
		return errors.New("the cluster key is in the configuration itself: put it into a file, and name that with cluster_key_file")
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
		return fmt.Errorf("%s has a new cluster key already. \"sennit status\" says what is left to do before \"sennit key rotate --finish\"", path)
	case s.KeyChange != nil || len(s.ClusterKeys) == 1 && s.ClusterKeys[0] != ring[0].ID():
		return errors.New("the cluster key is being changed already: copy the cluster key file from a machine that has the new one")
	case s.Info.Level < 7 || len(s.Behind) > 0:
		return errors.New("all masters and chunk servers have to run, with version 0.7 or newer. Not so: " + strings.Join(s.Behind, ", "))
	}
	if err := app.Replace(path, []byte(wire.Ring{wire.NewClusterKey(), ring[0]}.String())); err != nil {
		return err
	}
	fmt.Printf("%s has a new cluster key now, and below it the old one.\n\n", path)
	fmt.Printf("1. Copy that file to every other machine with the cluster key, in place of the one there: %s.\n", strings.Join(holders(s), ", "))
	fmt.Println("2. Restart SennitFS on each of these machines, one after another. Wait each time until \"sennit status\" shows it up again.")
	fmt.Println("3. When \"sennit status\" says that the old key can go: sennit key rotate --finish")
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
			return errors.New("the old key can't go yet:\n  " + l)
		}
		fmt.Fprintln(os.Stderr, "Going on although not all is ready:\n  "+l)
	}
	old := path + ".old"
	if err := os.WriteFile(old, []byte(ring.Old().String()+"\n"), 0o600); err != nil {
		return err
	}
	if err := app.Replace(path, []byte(ring[0].String()+"\n")); err != nil {
		return err
	}
	fmt.Printf("%s has only the new cluster key now.\n\n", path)
	fmt.Printf("1. Copy that file to every other machine with the cluster key: %s.\n", strings.Join(holders(s), ", "))
	fmt.Println("2. Restart SennitFS on each of these machines, one after another. Then the old key opens nothing any more.")
	fmt.Printf("3. The old key is in %s. It is only needed for a rescue from a copy of the metadata made before today: put it below the new one in the cluster key file then. Make a new copy with \"sennit master backup\", and delete it.\n", old)
	return nil
}

var renewCommand = &cli.Command{
	Name:  "renew",
	Usage: "Bring a key file up to date after the cluster key was changed",
	Description: "Parts that run do that by themselves. This is for one that doesn't run, or can't write its file: give its configuration, or --masters and --key-file. " +
		"It is still the same key, with the same rights.",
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
			fmt.Println("The key file is good for the new cluster key now.")
		} else {
			fmt.Println("The key file is up to date.")
		}
		return nil
	},
}
