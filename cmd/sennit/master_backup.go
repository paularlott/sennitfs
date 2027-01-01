package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/wire"
)

const (
	copyServers = 3 // chunk servers that get a copy, on different machines
	copyName    = "sennit-20060102T150405Z.copy"
)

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
		return "", errors.New("no master is active. To back up from one anyway, use --from")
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
		return errors.New("give a file name or --chunk-servers")
	case cmd.HasFlag("keep") && keep < 1:
		return errors.New("--keep must be 1 or more")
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
		return fmt.Errorf("there is no master named %q", from)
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
	var settled wire.Settled
	err = nil
	for range len(peers) + 2 { // which one is active may not be known yet
		var e *meta.Error
		if err = remote.Ask(ctx, "/master/settle", struct{}{}, &settled); err == nil || errors.As(err, &e) && e.Code != meta.NotActive && e.Code != meta.Unavailable {
			break
		}
	}
	if err != nil { // no master is active, or it is of an older version
		fmt.Fprintln(os.Stderr, "WARNING: the last synced changes of files that are being changed in small steps, such as databases, may be missing from the backup:", err)
	} else if settled.Left > 0 {
		fmt.Fprintf(os.Stderr, "WARNING: the copy lacks the last synced changes of %d files that are being changed: see the log of the active master\n", settled.Left)
	}
	r, err := remote.Caller.Do(ctx, http.MethodGet, peers[at].Addr, fmt.Sprintf("/master/copy?after=%d", settled.At), nil)
	if err != nil {
		return fmt.Errorf("master %s: %w", from, err)
	}
	size, err := io.Copy(tmp, r.Body)
	r.Body.Close()
	if err != nil {
		return fmt.Errorf("the backup from master %s was interrupted: %w", from, err)
	}
	// Only the cluster key can tell whether a copy was changed since. This one
	// came whole from a master that showed who it is.
	var info *master.CopyInfo
	if key, e := conf.Keys(); e == nil {
		info, err = master.CheckCopy(tmp, key)
	} else if _, err = tmp.Seek(0, io.SeekStart); err == nil {
		info, err = master.ReadCopyInfo(tmp)
	}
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
		return nil, 0, errors.Join(errors.New("no chunk server could store the backup"), err)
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
