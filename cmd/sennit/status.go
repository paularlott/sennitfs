package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/alert"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

var statusCommand = &cli.Command{
	Name:  "status",
	Usage: "Show the state of the masters, chunk servers and chunks",
	Description: "With --check, it shows the health of the cluster in one line, for programs like Nagios. The exit code is 0 if everything is healthy, 1 for a warning, " +
		"2 for a problem or if no active master is responding, and 3 if the health is unknown, for example without a key.",
	Flags: []cli.Flag{
		&cli.BoolFlag{Name: "check", Usage: "show one line and set the exit code: 0 healthy, 1 warning, 2 critical, 3 unknown"},
		&cli.DurationFlag{Name: "timeout", DefaultValue: 15 * time.Second, Usage: "how long --check waits for an answer"},
	},
	Run: func(ctx context.Context, cmd *cli.Command) error {
		if cmd.GetBool("check") {
			return check(ctx, cmd)
		}
		return ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
			return status(ctx, c, w)
		})(ctx, cmd)
	},
}

func status(ctx context.Context, c *client.Client, w *tabwriter.Writer) error {
	s, err := c.Status(ctx)
	if err != nil {
		return err
	}
	for _, l := range s.Single() {
		fmt.Fprintln(w, "NO REDUNDANCY: "+l)
	}
	for _, l := range s.OneHost() {
		fmt.Fprintln(w, "SAME MACHINE? "+l)
	}
	if s.Info.Level < s.Level && len(s.Behind) > 0 {
		fmt.Fprintf(w, "UPGRADE TO 0.%d not complete: %s\n", s.Level, strings.Join(s.Behind, ", "))
	}
	if k := s.KeyChange; k != nil && k.Done() {
		fmt.Fprintln(w, "NEW CLUSTER KEY: everything has it, so you can remove the old key: sennit key rotate --finish")
	} else if k != nil {
		for _, l := range k.Left() {
			fmt.Fprintln(w, "NEW CLUSTER KEY, not complete: "+l)
		}
	}
	if len(s.Guests) > 0 {
		fmt.Fprintln(w, "OTHER VERSION, seen in the last minute, update these before the next upgrade: "+strings.Join(s.Guests, ", "))
	}
	if s.Info.Maintenance {
		fmt.Fprintln(w, "MAINTENANCE: Until you end it, the cluster will not rebalance storage or repair under-replicated chunks. To end it: sennit maintenance off")
	}
	for _, a := range s.Alerts {
		if a.Raised == 0 || a.Kind == alert.Full && s.Space.Full != "" { // said below
			continue
		}
		word := "WARNING"
		if a.Level == meta.AlertBad {
			word = "PROBLEM"
		}
		if a.Ending {
			word = "PASSING " + word
		}
		fmt.Fprintf(w, "%s since %s: %s\n", word, time.Unix(0, a.Since).Format("2006-01-02 15:04"), a.Text)
	}
	if s.Space.Full != "" {
		fmt.Fprintln(w, "FULL, no more data can be written: "+s.Space.Full)
	}
	if s.Space.Waits != "" {
		fmt.Fprintln(w, "NO ROOM to create or move copies: "+s.Space.Waits)
	}
	for _, l := range s.Space.Filling {
		fmt.Fprintln(w, "NEARLY FULL: "+l)
	}
	fmt.Fprintln(w, "MASTER\tADDRESS\tSTATE\tEPOCH\tLAST ENTRY\tAPPLIED")
	for _, m := range s.Masters {
		mode := m.Mode
		if !m.Reachable {
			mode = fmt.Sprintf("NOT RESPONDING for %.0fs", m.SecondsSinceSeen)
		} else if m.Disk > 1 {
			mode += ", DISK FULL"
		} else if m.Disk > 0 {
			mode += ", disk nearly full"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\n", m.ID, m.Addr, mode, m.Epoch, m.LastIndex, m.Applied)
	}
	fmt.Fprintln(w)
	servers(w, s)
	fmt.Fprintln(w)
	activity(w, s)
	fmt.Fprintln(w)
	r := s.Repair
	if r.LastRound == 0 {
		fmt.Fprintln(w, "chunks\tfirst full check since this master became active not finished yet")
	} else {
		fmt.Fprintf(w, "chunks\t%d, last full check %s\n", r.Scanned, humanize.Time(time.Unix(0, r.LastRound)))
		fmt.Fprintf(w, "too few copies\t%d\n", r.Under)
		fmt.Fprintf(w, "too many copies\t%d\n", r.Over)
		fmt.Fprintf(w, "no copy left\t%d\n", r.Lost)
		fmt.Fprintf(w, "to be deleted\t%d%s\n", r.Unused, unusedText(&r, time.Now()))
		if r.Misplaced > 0 || r.Placed > 0 {
			fmt.Fprintf(w, "to be moved\t%d (%d copies moved to the right place since this master became active)\n", r.Misplaced, r.Placed)
		}
		if r.Sharing > 0 {
			fmt.Fprintf(w, "on one server\t%d have several copies on different disks of one server, as there are too few servers\n", r.Sharing)
		}
		if r.Archived > 0 {
			fmt.Fprintf(w, "archived\t%d\n", r.Archived)
		}
	}
	fmt.Fprintf(w, "just written\t%d are getting their other copies\n", r.Waiting)
	fmt.Fprintf(w, "being repaired\t%d (%d copies made, %d removed since this master became active)\n", r.Repairing, r.CopiesMade, r.CopiesCut)
	if n := s.Info.Unfilled - s.Info.Kept; n > 0 {
		fmt.Fprintf(w, "clones being filled\tat least %d folders left. Everything in them can already be used\n", n)
	}
	for _, x := range s.Stuck {
		fmt.Fprintf(w, "CAN'T BE USED\t%s since %s: %s. This is resolved once %s is back. To use the file without its latest changes instead: sennit repair give-up-journal %d\n",
			x.Path, humanize.Time(time.Unix(0, x.Since)), x.Why, strings.Join(x.Servers, " or "), x.Ino)
	}
	b := s.Balance
	switch {
	case s.Info.Maintenance && !b.Moving:
		fmt.Fprintln(w, "rebalancing\tstopped for maintenance")
	case b.Off && !b.Moving:
		fmt.Fprintln(w, "rebalancing\tturned off")
	case b.Moving:
		left := ""
		if b.Left > 0 {
			left = ", about " + humanize.IBytes(b.Left) + " left"
		}
		fmt.Fprintf(w, "rebalancing\tmoving chunks%s (%d moved since this master became active)\n", left, b.Moved)
	default:
		why := fullness(s.Servers)
		if b.Stuck {
			why = ": the emptier servers already have a copy, or the space is taken by other files" + strings.Replace(why, ":", ";", 1)
		}
		fmt.Fprintf(w, "rebalancing\tnothing to move%s (%d moved since this master became active)\n", why, b.Moved)
	}
	for _, d := range b.Drains {
		what, state := d.Server, "counting chunks"
		if d.Disk != "" {
			what += " " + d.Disk
		}
		if d.Known && d.Left == 0 {
			state = "drained, safe to remove"
		} else if d.Known {
			state = fmt.Sprintf("%d chunks left", d.Left)
			if d.Copied {
				state += ", already copied elsewhere, now being deleted here"
			} else if s.Space.Waits != "" {
				state += ", but there is no room for them elsewhere. It continues once there is"
			}
		}
		fmt.Fprintf(w, "draining %s\t%s\n", what, state)
	}
	return nil
}

// activity shows what clients do now, and copying between chunk servers.
func activity(w *tabwriter.Writer, s *meta.Status) {
	fmt.Fprintln(w, "BY CLIENTS NOW\tIOPS\tREADS/S\tREAD\tWRITES/S\tWRITTEN\tCOPIED FROM OTHERS")
	var all meta.Rates
	row := func(name string, r meta.Rates) {
		size := func(x float64) string { return humanize.Bytes(uint64(x)) + "/s" }
		fmt.Fprintf(w, "%s\t%.0f\t%.0f\t%s\t%.0f\t%s\t%s\n", name, r.Reads+r.Writes, r.Reads, size(r.Read), r.Writes, size(r.Written), size(r.Copied))
	}
	for _, x := range s.Servers {
		if !x.Up {
			continue
		}
		r := x.Traffic.Now
		row("on "+x.ID, r)
		all.Read, all.Written, all.Copied = all.Read+r.Read, all.Written+r.Written, all.Copied+r.Copied
		all.Reads, all.Writes = all.Reads+r.Reads, all.Writes+r.Writes
	}
	row("whole cluster", all)
}

// fullness says how full the disks are that chunks are kept even on. That is
// with all that is on them, so a server with few chunks can be the fullest.
func fullness(l []meta.ServerStatus) string {
	var least, most uint64
	n := 0
	for _, s := range l {
		for _, d := range s.DiskStats {
			if !s.Up || !d.Up || s.Draining || slices.Contains(s.DrainDisks, d.ID) || d.Total == 0 {
				continue
			}
			full := (100*(d.Total-min(d.Free, d.Total)) + d.Total/2) / d.Total
			if n++; n == 1 {
				least, most = full, full
			}
			least, most = min(least, full), max(most, full)
		}
	}
	switch {
	case n < 2:
		return ""
	case least == most:
		return fmt.Sprintf(": all disks are %d%% full", most)
	}
	return fmt.Sprintf(": disks are %d to %d%% full, including other files", least, most)
}

// unusedText says when the first chunks that nothing uses will be deleted.
func unusedText(r *meta.RepairStatus, now time.Time) string {
	if r.Unused == 0 || r.UnusedNext == 0 {
		return ""
	}
	if left := time.Unix(0, r.UnusedNext).Sub(now); left > time.Minute {
		return ", in about " + plainTime(left.Round(time.Minute))
	}
	return ", soon"
}

// plainTime is a time without the parts that are zero, 26h for 26h0m0s.
func plainTime(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}
