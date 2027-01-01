package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/wire"
)

func rescue(ctx context.Context, cmd *cli.Command) error {
	file, servers := cmd.GetStringArg("file"), cmd.GetString("chunk-servers")
	if (file == "") == (servers == "") {
		return errors.New("give either a file or --chunk-servers")
	}
	conf, err := load(cmd)
	if err != nil {
		return err
	}
	if err := conf.CanRescue(); err != nil {
		return err
	}
	key, err := conf.Keys()
	if err != nil {
		return err
	}
	remote, err := conf.Remote()
	if err != nil {
		return err
	}
	peers, err := conf.Peers()
	if err != nil {
		return err
	}
	// One master's own data is better than any copy.
	for id, s := range statuses(ctx, remote.Caller, peers) {
		if s.Last.Index > 0 {
			return fmt.Errorf("master %s is running and has data (it is %s). Back that up with \"sennit master backup --from %s FILE\", stop the master, and use that backup", id, s.Mode, id)
		}
	}
	var f *os.File
	if file != "" {
		if f, err = os.Open(file); err != nil {
			return err
		}
	} else {
		if f, file, err = fetchCopy(ctx, remote.Caller, strings.Split(servers, ","), conf.Data, key); err != nil {
			return err
		}
		defer os.Remove(f.Name())
	}
	defer f.Close()
	info, err := master.CheckCopy(f, key)
	if err != nil {
		return err
	}
	made, unused := time.Unix(0, info.At), time.Duration(info.Unused)
	fmt.Printf("%s: created %s (%s) from master %s, with %d files of %s in all.\n", file, made.Format(time.DateTime), humanize.Time(made), info.Master, info.Files, humanize.IBytes(uint64(info.Bytes)))
	fmt.Println("All changes made after that will be lost: newer files will be gone, and files deleted since will be back.")
	fmt.Println("The same goes for keys: newer ones won't work, and keys revoked since will work again. See \"sennit key list\".")
	if time.Since(made) > unused {
		fmt.Printf("If the old masters kept running for more than %s after that, files changed or deleted in that time may have lost their content.\n", unused)
	}
	if err := confirm(ctx, cmd, "Start again from this backup? The old masters will no longer be able to join."); err != nil {
		return err
	}
	if err := app.Rescue(conf, f, logger(os.Stderr, "error")); err != nil {
		return err
	}
	fmt.Printf("%s is now the only master. Start it, and the cluster will work again.\n", conf.Name)
	fmt.Println("Its disk has the only copy of the metadata until you add more masters. Start two more without data, and add each one: \"sennit master add NAME=HOST:PORT\".")
	fmt.Println("Restart all S3 and NFS servers, and remount all mounts. Otherwise they may keep showing changes made after the backup.")
	fmt.Println("When all chunk servers are back, run \"sennit repair damaged\" to list files that lost their content.")
	return nil
}

// fetchCopy gets the newest copy that is whole from chunk servers.
func fetchCopy(ctx context.Context, call *wire.Caller, addrs []string, dir string, key wire.Ring) (*os.File, string, error) {
	type at struct{ name, addr string }
	var l []at
	for _, a := range addrs {
		a = strings.TrimSpace(a)
		for _, c := range listCopies(ctx, call, a) {
			l = append(l, at{c.Name, a})
		}
	}
	slices.SortStableFunc(l, func(a, b at) int { return strings.Compare(b.name, a.name) })
	if len(l) == 0 {
		return nil, "", errors.New("these chunk servers have no backup, or aren't responding")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, "", err
	}
	for _, c := range l {
		f, err := os.CreateTemp(dir, "rescue-")
		if err != nil {
			return nil, "", err
		}
		r, err := call.Do(ctx, http.MethodGet, c.addr, "/copies/"+c.name, nil)
		if err == nil {
			_, err = io.Copy(f, r.Body)
			r.Body.Close()
		}
		if err == nil {
			_, err = master.CheckCopy(f, key)
		}
		if err == nil {
			return f, c.name + " on " + c.addr, nil
		}
		f.Close()
		os.Remove(f.Name())
		fmt.Fprintf(os.Stderr, "sennit: warning: %s on %s can't be used: %v\n", c.name, c.addr, err)
	}
	return nil, "", errors.New("none of the backups on these chunk servers can be used")
}

func damaged(ctx context.Context, cmd *cli.Command) error {
	return ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
		conf, err := load(cmd)
		if err != nil {
			return err
		}
		remote, err := conf.Remote()
		if err != nil {
			return err
		}
		if _, err := c.Status(ctx); err != nil { // waits for an active master
			return err
		}
		var d wire.Damaged
		for range len(conf.Masters) + 1 { // the first may not be the active one
			if err = remote.Ask(ctx, "/master/damaged", &wire.QDamaged{Max: cmd.GetInt("max")}, &d); err == nil {
				break
			}
		}
		if err != nil {
			return err
		}
		for _, p := range d.Paths {
			fmt.Println(p)
		}
		note := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
		note("%d files can't be read now.", d.Files)
		if len(d.Down) > 0 {
			note("Chunk servers that are down, and may have what is missing: %s", strings.Join(d.Down, ", "))
		}
		if len(d.Unchecked) > 0 {
			note("Not compared with the records yet, so more may come: %s", strings.Join(d.Unchecked, ", "))
		}
		if d.Rescued > 0 {
			note("This cluster was rescued on %s from a copy made on %s. Chunks that aren't in that: %d, with %s. They are kept until %s.",
				time.Unix(0, d.Rescued).Format(time.DateTime), time.Unix(0, d.CopyAt).Format(time.DateTime), d.Unknown, humanize.IBytes(d.UnknownBytes), time.Unix(0, d.KeptUntil).Format(time.DateOnly))
		}
		return nil
	})(ctx, cmd)
}
