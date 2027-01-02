package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/send"
)

const (
	sendsWhat    = "Both are given as BUCKET:PATH, and BUCKET: is the whole bucket. The bucket in TO must already exist. Run it again, for example from cron, to %s what changed since.\n\n"
	sendsReach   = "This machine must be able to reach the masters and chunk servers of both clusters. "
	sendsMixed   = "While it runs, TO has a mix of old and new files. "
	sendsChanges = "Changes that others make in TO are not noticed, unless you use --all to compare everything by size and time."
)

var sendCommand = &cli.Command{
	Name:  "send",
	Usage: "Send a folder to another cluster, and only what changed since the last time",
	Description: "Makes TO on the other cluster the same as FROM here. " + fmt.Sprintf(sendsWhat, "send") +
		"For the other cluster, give --to-masters and --to-key-file, such as the token of a user there who can write to the bucket. " + sendsReach + "Files are sent from a snapshot of the bucket. Unless you choose one with --snapshot, the command creates it, which needs a key with the role admin, and keeps it until the next send.\n\n" +
		sendsMixed + "With --keep, a snapshot is created there once everything has arrived. That needs a key that can also manage the other cluster. " + sendsChanges,
	Arguments: []cli.Argument{arg("from", "the folder to send, as BUCKET:PATH"), arg("to", "the folder there, as BUCKET:PATH")},
	Flags:     sendFlags("to", "send", "here", "there"),
	Run:       between("to"),
}

var receiveCommand = &cli.Command{
	Name:  "receive",
	Usage: "Get a folder from another cluster, such as a backup, and only what changed since the last time",
	Description: "Makes TO here the same as FROM on the other cluster. It is the opposite of send, and can restore what was sent. " + fmt.Sprintf(sendsWhat, "receive") +
		"For the other cluster, give --from-masters and --from-key-file. " + sendsReach + "Files are read from a snapshot of the bucket there. With --snapshot, you choose an existing one, and a token that can only read the bucket is enough. Otherwise the command creates one there, which needs a key that can manage the other cluster, and keeps it until the next time.\n\n" +
		sendsMixed + "With --keep, a snapshot is created here once everything has arrived. " + sendsChanges,
	Arguments: []cli.Argument{arg("from", "the folder there, as BUCKET:PATH"), arg("to", "the folder here, as BUCKET:PATH")},
	Flags:     sendFlags("from", "receive", "there", "here"),
	Run:       between("from"),
}

// sendFlags are those of both. other is which of the two places is on the other
// cluster, "from" or "to".
func sendFlags(other, does, source, dest string) []cli.Flag {
	return []cli.Flag{
		&cli.StringSliceFlag{Name: other + "-masters", Usage: "masters of the other cluster, as name=host:port"},
		&cli.StringFlag{Name: other + "-key-file", Usage: "file with a key or token of the other cluster"},
		&cli.StringFlag{Name: other + "-config", Usage: "configuration file with the masters and key of the other cluster, instead of the two flags above"},
		&cli.StringFlag{Name: "snapshot", Usage: does + " this existing snapshot of the bucket in FROM, or \"latest\" for the newest (default: create one " + source + ")"},
		&cli.StringFlag{Name: "keep", Usage: "create a snapshot " + dest + " afterwards, and keep it this long, like 30d"},
		&cli.StringFlag{Name: "chown", Usage: "set this owner and group on everything " + dest + ": 33:33, www-data:www-data, 33 for only the owner or :33 for only the group. Names are looked up on this machine"},
		&cli.BoolFlag{Name: "replace", Usage: "allow a folder in TO that has other files in it. Files that aren't in FROM are deleted"},
		&cli.BoolFlag{Name: "all", Usage: "compare all files by size and time"},
		&cli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "show each file and folder"},
	}
}

// between sends from this cluster to another, or from that to this one.
func between(other string) func(context.Context, *cli.Command) error {
	sent, dest := "sent", "there"
	if other == "from" {
		sent, dest = "received", "here"
	}
	return ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		var path [2]string
		for n, name := range []string{"from", "to"} {
			s := cmd.GetStringArg(name)
			var err error
			if path[n], err = explicit(s); err != nil {
				return err
			}
		}
		var conf *app.Config
		var err error
		switch file := cmd.GetString(other + "-config"); {
		case file != "":
			conf, err = app.Load(file)
		case len(cmd.GetStringSlice(other+"-masters")) == 0 || cmd.GetString(other+"-key-file") == "":
			err = fmt.Errorf("give --%[1]s-masters and --%[1]s-key-file, or --%[1]s-config", other)
		default:
			conf, err = app.Reach(cmd.GetStringSlice(other+"-masters"), cmd.GetString(other+"-key-file"))
		}
		if err != nil {
			return fmt.Errorf("the other cluster: %w", err)
		}
		remote, err := conf.Remote()
		if err != nil {
			return fmt.Errorf("the other cluster: %w", err)
		}
		there := client.New(client.Config{Cluster: remote, Gateway: fmt.Sprintf("send-%d-%d", os.Getpid(), time.Now().UnixNano()), Kind: "cli", Patience: 30 * time.Second})
		defer there.Close()
		defer func() {
			if conf.StaleKey() { // the other cluster's
				renew(conf, remote)
			}
		}()
		o := send.Options{Replace: cmd.GetBool("replace"), All: cmd.GetBool("all"), Snapshot: cmd.GetString("snapshot")}
		if s := cmd.GetString("keep"); s != "" {
			if o.Keep, err = meta.ParseSpan(s); err != nil {
				return fmt.Errorf("--keep: %w", err)
			}
		}
		if o.UID, o.GID, err = owners(cmd.GetString("chown")); err != nil {
			return err
		}
		if cmd.GetBool("verbose") {
			var mu sync.Mutex
			o.Say = func(what, path string) {
				mu.Lock()
				defer mu.Unlock()
				fmt.Printf("%-6s %s\n", what, path)
			}
		}
		src, dst := c, there
		if other == "from" {
			src, dst = there, c
		}
		began := time.Now()
		r, err := send.Send(ctx, src, dst, path[0], path[1], o)
		if r != nil {
			what := "what changed"
			if r.Whole {
				what = "all compared"
			}
			fmt.Printf("%s: %s files, %s folders and %s links %s, %s changed in part, %s deleted, %s read, in %.1f s, from snapshot %s\n", what, humanize.Comma(int64(r.Files)), humanize.Comma(int64(r.Folders)),
				humanize.Comma(int64(r.Others)), sent, humanize.Comma(int64(r.Changed)), humanize.Comma(int64(r.Deleted)), humanize.IBytes(uint64(r.Bytes)), time.Since(began).Seconds(), r.Snapshot)
		}
		if err != nil && r == nil {
			return err // it hasn't begun
		} else if err != nil {
			return fmt.Errorf("not everything was %s, run it again to continue: %w", sent, err)
		}
		if r.Again {
			fmt.Printf("%s already has this snapshot. To undo changes that were made there since, use --all\n", cmd.GetStringArg("to"))
		}
		if r.NotKept != nil {
			return fmt.Errorf("everything was %s, but the snapshot %s could not be created: %w", sent, dest, r.NotKept)
		}
		return nil
	})
}
