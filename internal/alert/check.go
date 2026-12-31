// Package alert finds what is wrong with a cluster, keeps track of what was told
// of it, and tells it by email and webhook.
//
// The active master looks every few seconds (Check), and notes what it finds in a
// Book. That says when something has lasted long enough to be told, and when it is
// really over. What each way of telling still has to say follows from the book, so
// a message that couldn't be sent needs no queue: the next attempt says what is
// true then.
package alert

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/paularlott/sennitfs/internal/meta"
)

// The kinds there are.
const (
	Master     = "master"     // one is down
	Server     = "server"     // a chunk server is down
	Disk       = "disk"       // broken or missing, on a server that is up
	Copies     = "copies"     // chunks with too few
	Lost       = "lost"       // chunks with none
	Damaged    = "damaged"    // copies that turned out to be damaged
	Full       = "full"       // so full that something can't be written
	DiskFull   = "diskfull"   // or nearly
	MasterFull = "masterfull" // the disk of one, or nearly
	Space      = "space"      // the same for all disks together
	Quota      = "quota"      // a bucket near its quota
	Snapshot   = "snapshot"   // a scheduled one that isn't made
	Stuck      = "stuck"      // files that can't be used until a server is back
	Clock      = "clock"      // one that differs
	Version    = "version"    // the same
	Sending    = "sending"    // these messages can't be sent
)

// Limits are what is still well.
type Limits struct {
	DiskFull, SpaceFull, QuotaFull int // in percent
	// ClockBy is how much clocks may differ.
	ClockBy time.Duration
}

func (l *Limits) defaults() {
	def := func(p *int, v int) {
		if *p <= 0 {
			*p = v
		}
	}
	def(&l.DiskFull, 90)
	def(&l.SpaceFull, 85)
	def(&l.QuotaFull, 90)
	if l.ClockBy <= 0 {
		l.ClockBy = 5 * time.Second
	}
}

// Found is something that is wrong now.
type Found struct {
	Key, Kind, Level, Text string
	// Until is set for what happened, rather than is so: it is told of for that long.
	Until int64
}

// Look is what one look at the cluster found.
type Look struct {
	Found []Found
	// Unknown are the beginnings of keys that nothing can be said about now. What
	// was wrong with those is taken to be so still.
	Unknown []string
}

func (l *Look) add(kind, name, level, f string, a ...any) {
	l.Found = append(l.Found, Found{Key: meta.Named(kind, name), Kind: kind, Level: level, Text: fmt.Sprintf(f, a...)})
}

func (l *Look) unknown(key string) bool {
	return slices.ContainsFunc(l.Unknown, func(p string) bool { return strings.HasPrefix(key, p) })
}

// most is how many of one kind are told of by themselves.
const most = 50

// Check says what is wrong, by the status and the buckets. now is the log's
// time, and zone how many seconds the master's clock is before UTC. It reads
// nothing else, so it costs next to nothing.
func Check(st *meta.Status, buckets []*meta.Bucket, lim Limits, now int64, zone int) *Look {
	lim.defaults()
	l := &Look{}
	if st.Space.Full != "" {
		l.add(Full, "", meta.AlertBad, "Nothing more can be written: %s.", st.Space.Full)
	}
	versions := map[string]bool{}
	clock := func(what string, by int64) {
		if d := time.Duration(by).Abs(); d > lim.ClockBy {
			way := "ahead of"
			if by < 0 {
				way = "behind"
			}
			l.add(Clock, what, meta.AlertWarn, "The clock of %s is %s %s that of the active master.", what, d.Round(time.Second), way)
		}
	}
	for _, m := range st.Masters {
		switch {
		case !m.Reachable:
			l.add(Master, m.ID, meta.AlertBad, "Master %s can't be reached.", m.ID)
			l.Unknown = append(l.Unknown, meta.Named(Clock, "master "+m.ID), meta.Named(MasterFull, m.ID))
			continue
		case strings.HasPrefix(m.Mode, "stopped"):
			l.add(Master, m.ID, meta.AlertBad, "Master %s no longer takes part: %s.", m.ID, strings.TrimPrefix(m.Mode, "stopped: "))
		}
		if m.Version != "" {
			versions[m.Version] = true
		}
		switch {
		case m.Disk > 1:
			l.add(MasterFull, m.ID, meta.AlertBad, "The disk of master %s is full.", m.ID)
		case m.Disk > 0:
			l.add(MasterFull, m.ID, meta.AlertWarn, "The disk of master %s is nearly full.", m.ID)
		}
		clock("master "+m.ID, m.ClockBy)
	}

	var total, free uint64
	for _, s := range st.Servers {
		if !s.Up {
			l.add(Server, s.ID, meta.AlertBad, "Chunk server %s is down.", s.ID)
			// Whatever is with its disks shows when it is back.
			l.Unknown = append(l.Unknown, meta.Named(Disk, s.ID+" "), meta.Named(DiskFull, s.ID+" "), meta.Named(Clock, "chunk server "+s.ID))
			continue
		}
		if s.Version != "" {
			versions[s.Version] = true
		}
		clock("chunk server "+s.ID, s.ClockBy)
		for _, d := range s.DiskStats {
			name := DiskName(s.ID, d.Path)
			switch {
			case d.Error != "":
				l.add(Disk, name, meta.AlertBad, "Disk %s on %s: %s", d.Path, s.ID, d.Error)
			case !d.Up:
				l.add(Disk, name, meta.AlertBad, "Disk %s on %s is down.", d.Path, s.ID)
			case d.Total > 0:
				used := d.Total - min(d.Free, d.Total)
				if p := percent(used, d.Total); p >= lim.DiskFull {
					level := meta.AlertWarn
					if p >= max(97, lim.DiskFull) {
						level = meta.AlertBad
					}
					l.add(DiskFull, name, level, "Disk %s on %s is %d%% full.", d.Path, s.ID, p)
				}
				if !s.Draining && !slices.Contains(s.DrainDisks, d.ID) {
					total, free = total+d.Total, free+min(d.Free, d.Total)
				}
			}
		}
	}
	if total == 0 {
		l.Unknown = append(l.Unknown, Space)
	} else if p := percent(total-free, total); p >= lim.SpaceFull {
		level := meta.AlertWarn
		if p >= max(95, lim.SpaceFull) {
			level = meta.AlertBad
		}
		l.add(Space, "", level, "The cluster is %d%% full: %s are free on all disks together.", p, humanize.Bytes(free))
	}
	if len(versions) > 1 {
		var names []string
		for v := range versions {
			names = append(names, v)
		}
		slices.Sort(names)
		l.add(Version, "", meta.AlertWarn, "Masters and chunk servers run different versions: %s.", strings.Join(names, ", "))
	}

	if r := st.Repair; r.LastRound == 0 {
		l.Unknown = append(l.Unknown, Copies, Lost)
	} else {
		if r.Lost > 0 {
			l.add(Lost, "", meta.AlertBad, "%s lost: in use, with no copy anywhere.", plural(r.Lost, "chunk is", "chunks are"))
		}
		if r.Under > 0 {
			l.add(Copies, "", meta.AlertBad, "%s too few copies.", plural(r.Under, "chunk has", "chunks have"))
		}
	}
	if n := len(st.Stuck); n > 0 {
		l.add(Stuck, "", meta.AlertBad, "%s be used until a chunk server is back: \"sennit status\" names them.", plural(uint64(n), "file can't", "files can't"))
	}

	var near, late []Found
	for _, b := range buckets {
		if b.Quota > 0 && b.Bytes > 0 {
			if p := percent(uint64(b.Bytes), b.Quota); p >= lim.QuotaFull {
				level := meta.AlertWarn
				if p >= 100 {
					level = meta.AlertBad
				}
				near = append(near, Found{Key: meta.Named(Quota, b.Name), Kind: Quota, Level: level,
					Text: fmt.Sprintf("Bucket %s has %d%% of its quota of %s.", b.Name, p, humanize.Bytes(b.Quota))})
			}
		}
		if slices.ContainsFunc(b.SnapRules(), func(r meta.SnapRule) bool { return r.Due(now, zone) }) {
			late = append(late, Found{Key: meta.Named(Snapshot, b.Name), Kind: Snapshot, Level: meta.AlertWarn,
				Text: fmt.Sprintf("The scheduled snapshot of bucket %s isn't made.", b.Name)})
		}
	}
	l.some(near, "buckets are near their quota")
	l.some(late, "buckets have no scheduled snapshot")
	return l
}

// some adds what was found of one kind. With very many, the last are one.
func (l *Look) some(f []Found, what string) {
	if len(f) > most {
		slices.SortFunc(f, func(a, b Found) int { return strings.Compare(a.Key, b.Key) })
		rest := f[most:]
		f = append(f[:most:most], Found{Key: rest[0].Kind + "/", Kind: rest[0].Kind, Level: meta.AlertWarn, Text: fmt.Sprintf("%d more %s.", len(rest), what)})
	}
	l.Found = append(l.Found, f...)
}

// DiskName is a disk in the key of an alert.
func DiskName(server, path string) string { return server + " " + path }

// percent is rounded down, so that 100 is really all.
func percent(n, of uint64) int { return int(float64(n) / float64(of) * 100) }

func plural(n uint64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
