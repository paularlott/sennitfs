package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/alert"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/command"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
)

// What programs that watch others take an exit code for.
const (
	checkOK = iota
	checkWarning
	checkCritical
	checkUnknown
)

var checkWords = [...]string{"OK", "WARNING", "CRITICAL", "UNKNOWN"}

// check says in one line and an exit code whether all is well.
func check(ctx context.Context, cmd *cli.Command) error {
	code, line := checked(ctx, cmd)
	fmt.Fprintf(os.Stdout, "SENNITFS %s: %s\n", checkWords[code], line)
	if code == checkOK {
		return nil
	}
	return command.Exit(code)
}

func checked(ctx context.Context, cmd *cli.Command) (code int, line string) {
	conf, err := load(cmd)
	if err != nil {
		return checkUnknown, oneLine(err.Error())
	}
	remote, err := conf.Remote()
	if err != nil {
		return checkUnknown, oneLine(err.Error())
	}
	limit := cmd.GetDuration("timeout")
	c := client.New(client.Config{Cluster: remote, Gateway: fmt.Sprintf("check-%d-%d", os.Getpid(), time.Now().UnixNano()), Kind: "cli", Patience: limit})
	defer c.Close()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		s, err := c.Status(ctx)
		switch {
		case err == nil && s.AlertsAt == 0 && ctx.Err() == nil:
			// A master that only just became active hasn't looked yet, and to it all
			// chunk servers seem to be down at first.
			if left, _ := ctx.Deadline(); time.Until(left) > 2*time.Second {
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
				}
				continue
			}
			fallthrough
		case err == nil:
			return verdict(s)
		case errors.Is(err, version.ErrOther), meta.CodeOf(err) == meta.Denied:
			return checkUnknown, oneLine(err.Error())
		}
		return checkCritical, "no active master answers: " + oneLine(err.Error())
	}
}

// verdict is what to say of a status.
func verdict(s *meta.Status) (code int, line string) {
	l := s.Alerts
	if s.AlertsAt == 0 {
		for _, f := range alert.Check(s, nil, alert.Limits{}, 0, 0).Found {
			l = append(l, meta.Alert{Key: f.Key, Kind: f.Kind, Level: f.Level, Text: f.Text})
		}
	}
	var bad, warn []string
	for _, a := range l {
		// Also what may still pass: who watches has a patience of his own.
		if a.Ending {
			continue
		}
		if a.Level == meta.AlertBad {
			bad = append(bad, oneLine(a.Text))
		} else {
			warn = append(warn, oneLine(a.Text))
		}
	}
	masters, servers := 0, 0
	for _, m := range s.Masters {
		if m.Reachable {
			masters++
		}
	}
	var total, free uint64
	for _, x := range s.Servers {
		if x.Up {
			servers++
			for _, d := range x.DiskStats {
				total, free = total+d.Total, free+min(d.Free, d.Total)
			}
		}
	}
	used := 0.0
	if total > 0 {
		used = 100 * float64(total-free) / float64(total)
	}
	line = fmt.Sprintf("%d masters and %d chunk servers are up, %d chunks, disks %.0f%% full", masters, servers, s.Repair.Scanned, used)
	switch text := append(bad, warn...); {
	case len(bad) > 0:
		code, line = checkCritical, some(text)
	case len(warn) > 0:
		code, line = checkWarning, some(text)
	}
	return code, line + fmt.Sprintf(" | masters_up=%d;;;0;%d servers_up=%d;;;0;%d chunks_under=%d chunks_lost=%d used=%.1f%%",
		masters, len(s.Masters), servers, len(s.Servers), s.Repair.Under, s.Repair.Lost, used)
}

func some(l []string) string {
	const most = 5
	if len(l) > most {
		l = append(l[:most:most], fmt.Sprintf("And %d more.", len(l)-most))
	}
	return strings.Join(l, " ")
}

// oneLine leaves out what would end the text for who reads it: what follows a |
// are figures.
func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "|", "/")), " ")
}
