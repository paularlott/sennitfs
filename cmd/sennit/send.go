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
	Usage: "Make a folder of another cluster the same as one here, sending only what changed",
	Description: "FROM and TO are written BUCKET:PATH, and BUCKET: is all of one. The bucket in TO has to be there. Run it again, by cron for example, to send what changed since.\n\n" +
		"The other cluster is reached with --to-masters and --to-key-file, such as the token of one of its users who may write to the bucket. This machine has to reach its masters and chunk servers. Here a key for the role admin is needed, as a snapshot of the bucket is made to send from. It is kept until the next send.\n\n" +
		"While it runs TO has old and new files. With --keep a snapshot is made there when all has arrived, for which that key has to control the cluster too. What others change in TO isn't noticed: --all compares everything by size and time.",
	Arguments: []cli.Argument{arg("from", "the folder to send, as BUCKET:PATH"), arg("to", "the folder there, as BUCKET:PATH")},
	Flags: []cli.Flag{
		&cli.StringSliceFlag{Name: "to-masters", Usage: "masters of the other cluster, as name=host:port"},
		&cli.StringFlag{Name: "to-key-file", Usage: "file with a key or token of the other cluster"},
		&cli.StringFlag{Name: "to-config", Usage: "a configuration with both, instead"},
		&cli.StringFlag{Name: "keep", Usage: "then make a snapshot there and keep it this long, like 30d"},
		&cli.BoolFlag{Name: "replace", Usage: "also if TO has something else in it: what isn't in FROM is deleted"},
		&cli.BoolFlag{Name: "all", Usage: "compare all files by size and time"},
		&cli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "show each file and folder"},
	},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		var path [2]string
		for n, name := range []string{"from", "to"} {
			s := cmd.GetStringArg(name)
			if _, _, ok := inBucket(s); !ok {
				return fmt.Errorf("%s isn't BUCKET:PATH", s)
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
			return fmt.Errorf("not all was sent, run it again to go on: %w", err)
		}
		if r.NotKept != nil {
			return fmt.Errorf("all was sent, but no snapshot was made there: %w", r.NotKept)
		}
		return nil
	}),
}
