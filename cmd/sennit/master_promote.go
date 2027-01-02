package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/mlog"
)

// promoteMaster has a master that is left go on alone.
func promoteMaster(ctx context.Context, cmd *cli.Command) error {
	conf, err := load(cmd)
	if err != nil {
		return err
	}
	remote, err := conf.Remote()
	if err != nil {
		return err
	}
	p, done, err := app.Promote(conf, logger(os.Stderr, "error"))
	if err != nil {
		return err
	}
	defer done()
	var others []string
	for _, m := range p.Others {
		// One that isn't dead may have what this one lacks.
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var s mlog.Status
		err := remote.Caller.Call(ctx, m.Addr, "/master/ping", struct{}{}, &s)
		cancel()
		if err == nil {
			return fmt.Errorf("master %s at %s is running (it is %s). Start this one again, and the two should work together. If they don't, stop %s first", m.ID, m.Addr, s.Mode, m.ID)
		}
		others = append(others, m.ID)
		fmt.Printf("Master %s at %s doesn't respond: %v\n", m.ID, m.Addr, err)
	}
	fmt.Printf("%s has %d files, and its last change is from %s (%s).\n", conf.Name, p.Files, p.At.Format(time.DateTime), humanize.Time(p.At))
	switch {
	case p.All():
		fmt.Println("It has every confirmed change.")
	case p.Lacks == "data":
		fmt.Println("Its data is known to be INCOMPLETE: confirmed changes may be missing.")
	case p.Lacks == "tail":
		fmt.Println("This machine lost power, so confirmed changes from the last moment before that may be missing.")
	default:
		fmt.Println("Confirmed changes may be missing that only the other masters have.")
	}
	gone := strings.Join(others, " and ")
	if err := confirm(ctx, cmd, fmt.Sprintf("Make %s the only master? Only do this if %s will stay off: the data there can't be used again.", conf.Name, gone)); err != nil {
		return err
	}
	old, err := p.Do()
	if err != nil {
		return err
	}
	fmt.Printf("%s is now the only master. Start it, and the cluster will work again.\n", conf.Name)
	if !p.All() {
		fmt.Println("Restart all S3 and NFS servers, and remount all mounts. Otherwise they may keep showing changes that this master doesn't have.")
	}
	fmt.Printf("If %s comes back, move the folder \"master\" in its data folder away before you start it.\n", gone)
	fmt.Println("This disk has the only copy of the metadata until you add another master: \"sennit master add NAME=HOST:PORT\".")
	fmt.Printf("The data from before is in %s. Delete it when all is well.\n", old)
	return nil
}
