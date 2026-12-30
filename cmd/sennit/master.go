package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/master"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/mlog"
	"github.com/paularlott/sennit/internal/wire"
)

const (
	copyServers = 3 // chunk servers that get a copy, on different machines
	copyName    = "sennit-20060102T150405Z.copy"
)

var masterCommand = &cli.Command{
	Name:  "master",
	Usage: "Add and remove masters, copy the metadata, and start again from a copy when all masters are lost",
	Commands: append(changeMasters, []*cli.Command{
		{
			Name: "backup", Usage: "Copy the metadata of the running cluster to a file, or to chunk servers",
			Description: "The file has buckets, folders, files, S3 users and where chunks are, but no content of files. It is there whole or not at all, so this can be run by cron. It is taken from a master that isn't the active one, if there is one.\n\nContent that nothing uses any more is deleted after a while (unused_time in [master], 10 minutes unless set). A copy older than that has files whose content is gone: those that were changed or deleted since. Set unused_time to more than the time between copies to prevent that.",
			Arguments:   []cli.Argument{&cli.StringArg{Name: "file", Usage: "the file to write; not needed with --chunk-servers"}},
			Flags: []cli.Flag{
				&cli.IntFlag{Name: "keep", Usage: "how many copies to keep, with this one: the ones before are FILE.1, FILE.2 and so on (default: 1, and 3 on chunk servers)"},
				&cli.BoolFlag{Name: "chunk-servers", Usage: "put it on the disks of up to 3 chunk servers, on different machines"},
				&cli.StringFlag{Name: "from", Usage: "the master to take it from, whatever state it is in"},
			},
			Run: backup,
		},
		{
			Name: "rescue", Usage: "Make this machine the first master again from a copy, when ALL masters are lost",
			Description: "Run it on one machine that is to be a master, with its configuration, while no master runs. Then start this master, which is the only one, and add others that have no data. What was done after the copy was made is lost.",
			Arguments:   []cli.Argument{&cli.StringArg{Name: "file", Usage: "the copy; not needed with --chunk-servers"}},
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "chunk-servers", Usage: "take the newest copy on these chunk servers, as host:port, by comma"},
				&cli.BoolFlag{Name: "yes", Usage: "don't ask"},
			},
			Run: rescue,
		},
		{
			Name: "damaged", Usage: "List files that can't be read now, as no chunk server that is up has all of their content",
			Flags: []cli.Flag{&cli.IntFlag{Name: "max", DefaultValue: 1000, Usage: "files to list at most"}},
			Run:   damaged,
		},
	}...),
}

// statuses asks all masters how they are. Those that don't answer are left out.
func statuses(ctx context.Context, call *wire.Caller, peers []wire.Peer) map[string]mlog.Status {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out := map[string]mlog.Status{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Go(func() {
			var s mlog.Status
			if call.Call(ctx, p.Addr, "/master/ping", struct{}{}, &s) == nil {
				mu.Lock()
				out[p.ID] = s
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return out
}

// source chooses the master to take a copy from: a follower that is up to date,
// so that the active one isn't slowed.
func source(st map[string]mlog.Status) (id string, err error) {
	active := ""
	for i, s := range st {
		if s.Mode == "active" && (active == "" || s.Promised > st[active].Promised) {
			active = i
		}
	}
	if active == "" {
		return "", errors.New("no master is active. --from takes a copy from one all the same")
	}
	id = active
	for i, s := range st {
		if s.Mode == "following" && s.Applied+1000 >= st[active].Applied && (id == active || s.Applied > st[id].Applied) {
			id = i
		}
	}
	return id, nil
}

func backup(ctx context.Context, cmd *cli.Command) error {
	file, servers, keep := cmd.GetStringArg("file"), cmd.GetBool("chunk-servers"), cmd.GetInt("keep")
	switch {
	case file == "" && !servers:
		return errors.New("name a file, or give --chunk-servers")
	case cmd.HasFlag("keep") && keep < 1:
		return errors.New("--keep has to be 1 or more")
	}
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
	from := cmd.GetString("from")
	if from == "" {
		if from, err = source(statuses(ctx, remote.Caller, peers)); err != nil {
			return err
		}
	}
	at := slices.IndexFunc(peers, func(p wire.Peer) bool { return p.ID == from })
	if at < 0 {
		return fmt.Errorf("no master is called %q", from)
	}

	dir, begun := filepath.Dir(file), time.Now()
	if file == "" {
		dir = os.TempDir()
	}
	tmp, err := os.CreateTemp(dir, ".sennit-copy-") // only this user can read it
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // unless it was renamed
	defer tmp.Close()
	r, err := remote.Caller.Do(ctx, http.MethodGet, peers[at].Addr, "/master/copy", nil)
	if err != nil {
		return fmt.Errorf("master %s: %w", from, err)
	}
	size, err := io.Copy(tmp, r.Body)
	r.Body.Close()
	if err != nil {
		return fmt.Errorf("the copy from master %s broke off: %w", from, err)
	}
	info, err := master.CheckCopy(tmp, conf.Key())
	if err != nil {
		return err
	}

	last := int64(0) // when the one before was made
	var on []string
	if servers {
		var before int64
		if on, before, err = toServers(ctx, remote, tmp, size, info, max(keep, 0)); err != nil {
			return err
		}
		last = before
	}
	if file != "" {
		if f, err := os.Open(file); err == nil {
			if i, err := master.ReadCopyInfo(f); err == nil {
				last = max(last, i.At)
			}
			f.Close()
		}
		if err := tmp.Sync(); err != nil {
			return err
		}
		for n := keep - 1; n > 0; n-- {
			older := file
			if n > 1 {
				older = fmt.Sprintf("%s.%d", file, n-1)
			}
			if err := os.Rename(older, fmt.Sprintf("%s.%d", file, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := os.Rename(tmp.Name(), file); err != nil {
			return err
		}
		if err := meta.SyncDir(dir); err != nil {
			return err
		}
		on = append([]string{file}, on...)
	}
	fmt.Printf("%s: metadata of %d files from master %s, %s in %s\n", strings.Join(on, ", "), info.Files, from, humanize.IBytes(uint64(size)), time.Since(begun).Round(100*time.Millisecond))
	if gap := time.Duration(info.At - last); last > 0 && gap > time.Duration(info.Unused) {
		fmt.Fprintf(os.Stderr, "sennit: warning: the copy before was made %s earlier, but unused content is kept for only %s (unused_time in [master]). After a rescue, files changed or deleted since the copy can be without their content.\n",
			gap.Round(time.Second), time.Duration(info.Unused))
	}
	return nil
}

// toServers puts a copy on chunk servers. before is when the newest one there was
// made, 0 for none.
func toServers(ctx context.Context, remote *wire.Remote, f *os.File, size int64, info *master.CopyInfo, keep int) (on []string, before int64, err error) {
	c := client.New(client.Config{Cluster: remote, Gateway: fmt.Sprintf("cli-%d-%d", os.Getpid(), time.Now().UnixNano()), Kind: "cli", Patience: 15 * time.Second})
	defer c.Close()
	s, err := c.Status(ctx)
	if err != nil {
		return nil, 0, err
	}
	if keep == 0 {
		keep = 3
	}
	free := func(x meta.ServerStatus) (n uint64) {
		for _, d := range x.DiskStats {
			n = max(n, d.Free)
		}
		return n
	}
	l := slices.DeleteFunc(s.Servers, func(x meta.ServerStatus) bool { return !x.Up || x.Draining })
	// The same ones each time, as long as they can: there the older ones go.
	had := map[string]bool{}
	for _, x := range l {
		for _, i := range listCopies(ctx, remote.Caller, x.Addr) {
			had[x.ID] = true
			if t, err := time.Parse(copyName, i.Name); err == nil {
				before = max(before, t.UnixNano())
			}
		}
	}
	slices.SortStableFunc(l, func(a, b meta.ServerStatus) int {
		if had[a.ID] != had[b.ID] {
			if had[a.ID] {
				return -1
			}
			return 1
		}
		if free(a) > free(b) {
			return -1
		}
		return 1
	})
	machines := map[string]bool{}
	name := time.Unix(0, info.At).UTC().Format(copyName)
	for _, x := range l {
		if len(on) == copyServers {
			break
		}
		if machines[x.Machine] {
			continue
		}
		if e := sendCopy(ctx, remote.Caller, x.Addr, name, f, size, keep); e != nil {
			err = fmt.Errorf("chunk server %s: %w", x.ID, e)
			fmt.Fprintln(os.Stderr, "sennit: warning:", err)
			continue
		}
		machines[x.Machine] = true
		on = append(on, x.ID)
	}
	if len(on) == 0 {
		return nil, 0, errors.Join(errors.New("no chunk server took the copy"), err)
	}
	return on, before, nil
}

func sendCopy(ctx context.Context, call *wire.Caller, addr, name string, f *os.File, size int64, keep int) error {
	r, err := call.Send(ctx, http.MethodPut, addr, fmt.Sprintf("/copies/%s?keep=%d", name, keep), io.NewSectionReader(f, 0, size), size)
	if err != nil {
		return err
	}
	return r.Body.Close()
}

func listCopies(ctx context.Context, call *wire.Caller, addr string) (l []wire.CopyFile) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if b, err := call.Bytes(ctx, http.MethodGet, addr, "/copies", nil); err == nil {
		meta.Decode(b, &l)
	}
	return l
}

func rescue(ctx context.Context, cmd *cli.Command) error {
	file, servers := cmd.GetStringArg("file"), cmd.GetString("chunk-servers")
	if (file == "") == (servers == "") {
		return errors.New("name either a file or --chunk-servers")
	}
	conf, err := load(cmd)
	if err != nil {
		return err
	}
	if err := conf.CanRescue(); err != nil {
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
			return fmt.Errorf("master %s runs and has data (it is %s). Take a copy of that with \"sennit master backup --from %s FILE\", stop it, and use that copy", id, s.Mode, id)
		}
	}
	var f *os.File
	if file != "" {
		if f, err = os.Open(file); err != nil {
			return err
		}
	} else {
		if f, file, err = fetchCopy(ctx, remote.Caller, strings.Split(servers, ","), conf.Data, conf.Key()); err != nil {
			return err
		}
		defer os.Remove(f.Name())
	}
	defer f.Close()
	info, err := master.CheckCopy(f, conf.Key())
	if err != nil {
		return err
	}
	made, unused := time.Unix(0, info.At), time.Duration(info.Unused)
	fmt.Printf("%s: made %s (%s) from master %s, with %d files of %s in all.\n", file, made.Format(time.DateTime), humanize.Time(made), info.Master, info.Files, humanize.IBytes(uint64(info.Bytes)))
	fmt.Println("All that was done after that is lost: files made since are gone, and files deleted since are back.")
	if time.Since(made) > unused {
		fmt.Printf("If the old masters went on for more than %s after it, files changed or deleted in that time can be without their content.\n", unused)
	}
	if !cmd.GetBool("yes") {
		fmt.Print("Start again from this copy? No old master can join any more. [y/N] ")
		if a, _ := bufio.NewReader(os.Stdin).ReadString('\n'); !strings.EqualFold(strings.TrimSpace(a), "y") {
			return errors.New("nothing was changed")
		}
	}
	if err := app.Rescue(conf, f, logger(os.Stderr, "error")); err != nil {
		return err
	}
	fmt.Printf("%s is the only master now. Start it, and the cluster works again.\n", conf.Name)
	fmt.Println("Until there are others, its disk has the only copy of the metadata. Start two more with no data, and add each: \"sennit master add NAME=HOST:PORT\".")
	fmt.Println("When all chunk servers are back, \"sennit master damaged\" lists files whose content is gone.")
	return nil
}

// fetchCopy gets the newest copy that is whole from chunk servers.
func fetchCopy(ctx context.Context, call *wire.Caller, addrs []string, dir string, key wire.ClusterKey) (*os.File, string, error) {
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
		return nil, "", errors.New("these chunk servers have no copy, or don't answer")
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
	return nil, "", errors.New("no copy on these chunk servers can be used")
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
