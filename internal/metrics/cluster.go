package metrics

import (
	"cmp"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
)

// MaxBuckets is how many buckets have metrics of their own: those with a quota
// first, and then the largest. Anybody who may make buckets could else make any
// number of series.
const MaxBuckets = 200

// Cluster writes how the cluster is, as the active master saw it last.
func Cluster(w *Writer, s *meta.Status, buckets []*meta.Bucket) {
	var last uint64
	for _, m := range s.Masters {
		last = max(last, m.LastIndex)
	}
	w.One(w.Gauge, "sennit_cluster_seen_timestamp_seconds", "When the active master looked last, in Unix time. The values below are from then.", float64(s.AlertsAt)/1e9)
	w.Gauge("sennit_cluster_master_up", "Whether the active master hears from a master.")
	for _, m := range s.Masters {
		w.Add(truth(m.Reachable), "master", m.ID)
	}
	w.Gauge("sennit_cluster_master_behind_entries", "Changes that a master doesn't have yet.")
	for _, m := range s.Masters {
		w.Add(float64(last-m.LastIndex), "master", m.ID)
	}

	w.Gauge("sennit_cluster_server_up", "Whether a chunk server is up.")
	for _, x := range s.Servers {
		w.Add(truth(x.Up), "server", x.ID)
	}
	w.Gauge("sennit_cluster_server_draining", "Whether a chunk server is being emptied.")
	for _, x := range s.Servers {
		w.Add(truth(x.Draining), "server", x.ID)
	}
	served := func(name, help string, read, written, copied func(*meta.Traffic) uint64) {
		w.Counter(name, help)
		for i := range s.Servers {
			x := &s.Servers[i]
			if x.Traffic.Instance == "" {
				continue // not heard from yet
			}
			w.Add(float64(read(&x.Traffic)), "server", x.ID, "what", "read")
			w.Add(float64(written(&x.Traffic)), "server", x.ID, "what", "written")
			w.Add(float64(copied(&x.Traffic)), "server", x.ID, "what", "copied")
		}
	}
	served("sennit_cluster_server_bytes_total", "Bytes read and written by clients on a chunk server, and copied to it from others.",
		func(t *meta.Traffic) uint64 { return t.Read }, func(t *meta.Traffic) uint64 { return t.Written }, func(t *meta.Traffic) uint64 { return t.Copied })
	served("sennit_cluster_server_operations_total", "The same as a number of reads, writes and copies.",
		func(t *meta.Traffic) uint64 { return t.Reads }, func(t *meta.Traffic) uint64 { return t.Writes }, func(t *meta.Traffic) uint64 { return t.Copies })

	disk := func(name, help string, value func(*meta.ServerStatus, *meta.DiskStatus) float64) {
		w.Gauge(name, help)
		for i := range s.Servers {
			for k := range s.Servers[i].DiskStats {
				x, d := &s.Servers[i], &s.Servers[i].DiskStats[k]
				w.Add(value(x, d), "server", x.ID, "disk", d.Path)
			}
		}
	}
	disk("sennit_cluster_disk_up", "Whether a disk works.", func(x *meta.ServerStatus, d *meta.DiskStatus) float64 { return truth(x.Up && d.Up) })
	disk("sennit_cluster_disk_size_bytes", "Room on a disk, or its limit.", func(_ *meta.ServerStatus, d *meta.DiskStatus) float64 { return float64(d.Total) })
	disk("sennit_cluster_disk_free_bytes", "Room left on it.", func(_ *meta.ServerStatus, d *meta.DiskStatus) float64 { return float64(d.Free) })
	disk("sennit_cluster_disk_used_bytes", "Taken by chunks.", func(_ *meta.ServerStatus, d *meta.DiskStatus) float64 { return float64(d.Used) })
	disk("sennit_cluster_disk_chunks", "Copies of chunks on it.", func(_ *meta.ServerStatus, d *meta.DiskStatus) float64 { return float64(d.Chunks) })

	r := s.Repair
	if r.LastRound != 0 { // else nothing is known yet
		w.One(w.Gauge, "sennit_cluster_checked_timestamp_seconds", "When the last look through all chunks ended, in Unix time. It counted those that follow.", float64(r.LastRound)/1e9)
		w.One(w.Gauge, "sennit_cluster_chunks", "Chunks there are.", float64(r.Scanned))
		w.Gauge("sennit_cluster_chunks_in_state", "Chunks with too few copies (under), too many (over), none at all (lost), copies at the wrong place (misplaced), those that nothing uses (unused), and archived ones.")
		for _, x := range []struct {
			state string
			n     uint64
		}{{"under", r.Under}, {"over", r.Over}, {"lost", r.Lost}, {"misplaced", r.Misplaced}, {"unused", r.Unused}, {"archived", r.Archived}} {
			w.Add(float64(x.n), "state", x.state)
		}
	}
	w.One(w.Gauge, "sennit_cluster_chunks_waiting", "Chunks just written that get their other copies now.", float64(r.Waiting))
	w.One(w.Gauge, "sennit_cluster_chunks_repairing", "Chunks being repaired.", float64(r.Repairing))
	w.Counter("sennit_cluster_copies_total", "Copies made, removed as too many, moved to where they belong and found damaged, since this master became active.")
	for _, x := range []struct {
		what string
		n    uint64
	}{{"made", r.CopiesMade}, {"removed", r.CopiesCut}, {"placed", r.Placed}, {"damaged", r.Damaged}} {
		w.Add(float64(x.n), "what", x.what)
	}
	w.One(w.Gauge, "sennit_cluster_balance_left_bytes", "About what is left to move until disks are equally full.", float64(s.Balance.Left))
	w.Gauge("sennit_cluster_drain_left_chunks", "Chunks still on a chunk server or disk that is being emptied. The disk is empty for a whole server.")
	for _, d := range s.Balance.Drains {
		if d.Known {
			w.Add(float64(d.Left), "server", d.Server, "disk", d.Disk)
		}
	}
	w.One(w.Gauge, "sennit_cluster_files_locked", "Files with locks.", float64(s.Locked))
	w.One(w.Gauge, "sennit_cluster_files_stuck", "Files that can't be used until a chunk server is back.", float64(len(s.Stuck)))

	w.One(w.Gauge, "sennit_cluster_buckets", "Buckets there are.", float64(len(buckets)))
	if len(buckets) > MaxBuckets {
		l := slices.Clone(buckets)
		slices.SortStableFunc(l, func(a, b *meta.Bucket) int {
			return cmp.Or(cmp.Compare(truth(b.Quota > 0), truth(a.Quota > 0)), cmp.Compare(b.Bytes, a.Bytes))
		})
		buckets = l[:MaxBuckets]
		slices.SortFunc(buckets, func(a, b *meta.Bucket) int { return strings.Compare(a.Name, b.Name) })
	}
	w.Gauge("sennit_cluster_bucket_size_bytes", "What the files of a bucket have, each counted once.")
	for _, b := range buckets {
		w.Add(float64(b.Bytes), "bucket", b.Name)
	}
	w.Gauge("sennit_cluster_bucket_files", "Files in it.")
	for _, b := range buckets {
		w.Add(float64(b.Files), "bucket", b.Name)
	}
	w.Gauge("sennit_cluster_bucket_quota_bytes", "Its quota, if it has one.")
	for _, b := range buckets {
		if b.Quota > 0 {
			w.Add(float64(b.Quota), "bucket", b.Name)
		}
	}

	w.Gauge("sennit_cluster_alerts", "Alerts there are, by kind and level (bad or warn).")
	type kind struct{ kind, level string }
	var kinds []kind
	n := map[kind]int{}
	for _, a := range s.Alerts {
		if k := (kind{a.Kind, a.Level}); a.Raised != 0 {
			if n[k]++; n[k] == 1 {
				kinds = append(kinds, k)
			}
		}
	}
	slices.SortFunc(kinds, func(a, b kind) int { return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.level, b.level)) })
	for _, k := range kinds {
		w.Add(float64(n[k]), "kind", k.kind, "level", k.level)
	}
}

// Traffic writes what a chunk server did since it was started.
func Traffic(w *Writer, t *meta.Traffic) {
	w.Counter("sennit_chunks_bytes_total", "Bytes read and written by clients on this chunk server, and copied to it from others.")
	w.Add(float64(t.Read), "what", "read")
	w.Add(float64(t.Written), "what", "written")
	w.Add(float64(t.Copied), "what", "copied")
	w.Counter("sennit_chunks_operations_total", "The same as a number of reads, writes and copies.")
	w.Add(float64(t.Reads), "what", "read")
	w.Add(float64(t.Writes), "what", "written")
	w.Add(float64(t.Copies), "what", "copied")
}

// MasterState is what a master knows of itself.
type MasterState struct {
	Active           bool
	Epoch            uint64
	Last, Applied    uint64
	Queries, Changes uint64
}

// Master writes it.
func Master(w *Writer, m *MasterState) {
	w.One(w.Gauge, "sennit_master_active", "Whether this master is the active one.", truth(m.Active))
	w.One(w.Gauge, "sennit_master_epoch", "Goes up each time another master becomes the active one.", float64(m.Epoch))
	w.One(w.Gauge, "sennit_master_last_entry", "The last change this master has.", float64(m.Last))
	w.One(w.Gauge, "sennit_master_applied_entry", "The last change that is in its state.", float64(m.Applied))
	w.Counter("sennit_master_requests_total", "Requests answered as the active master: questions and changes.")
	w.Add(float64(m.Queries), "what", "query")
	w.Add(float64(m.Changes), "what", "change")
}
