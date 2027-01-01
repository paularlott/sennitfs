package main

import (
	"context"
	"errors"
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

var sendCommand = &cli.Command{
	Name:  "send",
	Usage: "Send a folder to another cluster, and only what changed since the last time",
	Description: "Makes TO on the other cluster the same as FROM here. Both are given as BUCKET:PATH, and BUCKET: is the whole bucket. The bucket in TO must already exist. Run it again, for example from cron, to send what changed since.\n\n" +
		"For the other cluster, give --to-masters and --to-key-file, such as the token of a user there who can write to the bucket. This machine must be able to reach the masters and chunk servers of the other cluster. For this cluster you need a key with the role admin, because files are sent from a snapshot of the bucket. That snapshot is kept until the next send.\n\n" +
		"While it runs, TO has a mix of old and new files. With --keep, a snapshot is created there once everything has arrived. That needs a key that can also manage the other cluster. Changes that others make in TO are not noticed, unless you use --all to compare everything by size and time.",
	Arguments: []cli.Argument{arg("from", "the folder to send, as BUCKET:PATH"), arg("to", "the folder there, as BUCKET:PATH")},
	Flags: []cli.Flag{
		&cli.StringSliceFlag{Name: "to-masters", Usage: "masters of the other cluster, as name=host:port"},
		&cli.StringFlag{Name: "to-key-file", Usage: "file with a key or token of the other cluster"},
		&cli.StringFlag{Name: "to-config", Usage: "configuration file with the masters and key of the other cluster, instead of the two flags above"},
		&cli.StringFlag{Name: "keep", Usage: "create a snapshot there afterwards, and keep it this long, like 30d"},
		&cli.StringFlag{Name: "chown", Usage: "set this owner and group on everything there: 33:33, www-data:www-data, 33 for only the owner or :33 for only the group. Names are looked up on this machine"},
		&cli.BoolFlag{Name: "replace", Usage: "allow sending to a folder that has other files in it. Files that aren't in FROM are deleted"},
		&cli.BoolFlag{Name: "all", Usage: "compare all files by size and time"},
		&cli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "show each file and folder"},
	},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		var path [2]string
		for n, name := range []string{"from", "to"} {
			s := cmd.GetStringArg(name)
			if _, _, ok := inBucket(s); !ok {
				return fmt.Errorf("%s must be BUCKET:PATH", s)
			}
			var err error
			if path[n], err = stored(s); err != nil {
				return err
			}
		}
		var conf *app.Config
		var err error
		switch file := cmd.GetString("to-config"); {
		case file != "":
			conf, err = app.Load(file)
		case len(cmd.GetStringSlice("to-masters")) == 0 || cmd.GetString("to-key-file") == "":
			err = errors.New("give --to-masters and --to-key-file, or --to-config, for the other cluster")
		default:
			conf, err = app.Reach(cmd.GetStringSlice("to-masters"), cmd.GetString("to-key-file"))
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
		o := send.Options{Replace: cmd.GetBool("replace"), All: cmd.GetBool("all")}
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
		began := time.Now()
		r, err := send.Send(ctx, c, there, path[0], path[1], o)
		if r != nil {
			what := "what changed"
			if r.Whole {
				what = "all compared"
			}
			fmt.Printf("%s: %s files, %s folders and %s links sent, %s changed in part, %s deleted, %s read, in %.1f s\n", what, humanize.Comma(int64(r.Files)), humanize.Comma(int64(r.Folders)),
				humanize.Comma(int64(r.Others)), humanize.Comma(int64(r.Changed)), humanize.Comma(int64(r.Deleted)), humanize.IBytes(uint64(r.Bytes)), time.Since(began).Seconds())
		}
		if err != nil {
			return fmt.Errorf("not everything was sent, run it again to continue: %w", err)
		}
		if r.NotKept != nil {
			return fmt.Errorf("everything was sent, but the snapshot there could not be created: %w", r.NotKept)
		}
		return nil
	}),
}
