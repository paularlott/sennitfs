package metrics

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/timing"
)

var (
	comment = regexp.MustCompile(`^# (HELP|TYPE) ([a-z_]+) (.+)$`)
	value   = regexp.MustCompile(`^([a-z_]+)(?:\{((?:[a-z_]+="(?:[^"\\\n]|\\["\\n])*",?)+)\})? (\S+)$`)
)

// parse is as strict as the format is, and returns the values by what is before
// them.
func parse(t *testing.T, b []byte) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	begun := map[string]bool{}
	name, kind := "", ""
	if len(b) == 0 || b[len(b)-1] != '\n' {
		t.Error("the last line has no end")
	}
	for l := range strings.Lines(string(b)) {
		l = strings.TrimSuffix(l, "\n")
		if m := comment.FindStringSubmatch(l); m != nil {
			if m[1] == "HELP" {
				if begun[m[2]] {
					t.Errorf("%s is there twice", m[2])
				}
				begun[m[2]] = true
				name = m[2]
			} else if kind = m[3]; m[2] != name {
				t.Errorf("a type of %s within %s", m[2], name)
			}
			continue
		}
		m := value.FindStringSubmatch(l)
		if m == nil {
			t.Errorf("not a line of the format: %q", l)
			continue
		}
		base := m[1]
		if kind == "histogram" {
			base = regexp.MustCompile(`_(bucket|sum|count)$`).ReplaceAllString(base, "")
		}
		if base != name {
			t.Errorf("%s within %s", m[1], name)
		}
		if kind == "counter" && !strings.HasSuffix(name, "_total") {
			t.Errorf("a counter named %s", name)
		}
		v, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			t.Error(l, err)
		}
		k := strings.TrimSuffix(l, " "+m[3])
		if _, ok := out[k]; ok {
			t.Errorf("%s is there twice", k)
		}
		out[k] = v
	}
	return out
}

func TestCluster(t *testing.T) {
	s := &meta.Status{AlertsAt: 1.5e9, Locked: 2,
		Masters: []meta.MasterStatus{{ID: "m1", Reachable: true, LastIndex: 100}, {ID: "m2", LastIndex: 40}},
		Servers: []meta.ServerStatus{
			{Server: meta.Server{ID: "c1"}, Up: true, Traffic: meta.Traffic{Instance: "x", Read: 1e15, Writes: 7}, DiskStats: []meta.DiskStatus{{Path: "/a", Total: 100, Free: 10, Used: 80, Chunks: 3, Up: true}, {Path: "/b \"x\"\\\n", Error: "gone"}}},
			{Server: meta.Server{ID: "c2", Draining: true}}},
		Repair:  meta.RepairStatus{LastRound: 5e9, Scanned: 9, Under: 4, CopiesMade: 6, Damaged: 1},
		Balance: meta.BalanceStatus{Left: 11, Drains: []meta.Drain{{Server: "c2", Left: 3, Known: true}, {Server: "c1", Disk: "/a"}}},
		Alerts:  []meta.Alert{{Kind: "server", Level: "bad", Raised: 1}, {Kind: "server", Level: "bad", Raised: 1}, {Kind: "quota", Level: "warn"}}}
	w := &Writer{}
	Cluster(w, s, []*meta.Bucket{{Name: "a", Bytes: 5, Files: 1}, {Name: "b", Quota: 10}})
	got := parse(t, w.Bytes())
	for k, v := range map[string]float64{
		`sennit_cluster_seen_timestamp_seconds`:                      1.5,
		`sennit_cluster_master_up{master="m1"}`:                      1,
		`sennit_cluster_master_up{master="m2"}`:                      0,
		`sennit_cluster_master_behind_entries{master="m2"}`:          60,
		`sennit_cluster_server_up{server="c2"}`:                      0,
		`sennit_cluster_server_draining{server="c2"}`:                1,
		`sennit_cluster_server_bytes_total{server="c1",what="read"}`: 1e15,
		`sennit_cluster_disk_up{server="c1",disk="/a"}`:              1,
		`sennit_cluster_disk_up{server="c1",disk="/b \"x\"\\\n"}`:    0,
		`sennit_cluster_disk_free_bytes{server="c1",disk="/a"}`:      10,
		`sennit_cluster_chunks`:                                      9,
		`sennit_cluster_chunks_in_state{state="under"}`:              4,
		`sennit_cluster_chunks_in_state{state="lost"}`:               0,
		`sennit_cluster_copies_total{what="made"}`:                   6,
		`sennit_cluster_drain_left_chunks{server="c2",disk=""}`:      3,
		`sennit_cluster_bucket_size_bytes{bucket="a"}`:               5,
		`sennit_cluster_bucket_quota_bytes{bucket="b"}`:              10,
		`sennit_cluster_alerts{kind="server",level="bad"}`:           2,
	} {
		if x, ok := got[k]; !ok || x != v {
			t.Errorf("%s is %v (%v), not %v", k, x, ok, v)
		}
	}
	for _, k := range []string{`sennit_cluster_server_bytes_total{server="c2",what="read"}`, `sennit_cluster_bucket_quota_bytes{bucket="a"}`,
		`sennit_cluster_drain_left_chunks{server="c1",disk="/a"}`, `sennit_cluster_alerts{kind="quota",level="warn"}`} {
		if _, ok := got[k]; ok {
			t.Error("not known, and there:", k)
		}
	}
	// Before the first look through the chunks nothing is said of them.
	s.Repair = meta.RepairStatus{}
	w = &Writer{}
	if Cluster(w, s, nil); strings.Contains(string(w.Bytes()), "chunks_in_state") {
		t.Error("chunks are counted that nobody looked at")
	}
}

func TestVeryManyBuckets(t *testing.T) {
	var l []*meta.Bucket
	for i := range 5000 {
		b := &meta.Bucket{Name: fmt.Sprintf("b%04d", i), Bytes: int64(i)}
		if i == 7 {
			b.Quota = 1
		}
		l = append(l, b)
	}
	w := &Writer{}
	Cluster(w, &meta.Status{}, l)
	got, n := parse(t, w.Bytes()), 0
	for k := range got {
		if strings.HasPrefix(k, "sennit_cluster_bucket_size_bytes") {
			n++
		}
	}
	if _, ok := got[`sennit_cluster_bucket_size_bytes{bucket="b0007"}`]; !ok || n != MaxBuckets || got["sennit_cluster_buckets"] != 5000 {
		t.Error(ok, n)
	}
	if l[0].Name != "b0000" || l[7].Name != "b0007" {
		t.Error("the list was changed, which others read")
	}
}

func TestHTTP(t *testing.T) {
	s := &HTTP{Name: "s3"}
	srv := httptest.NewServer(s.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error("what the writer can do is hidden:", err)
		}
		if r.URL.Path == "/no" {
			w.WriteHeader(404)
		}
		w.Write([]byte("12345"))
	})))
	defer srv.Close()
	for _, x := range [][3]string{{"GET", "/", ""}, {"PUT", "/", "123"}, {"BREW", "/", ""}, {"POT", "/", ""}} {
		req, _ := http.NewRequest(x[0], srv.URL+x[1], strings.NewReader(x[2]))
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}
	srv.Close() // all are done
	w := &Writer{}
	Servers(w, []*HTTP{s, {Name: "ui"}})
	got := parse(t, w.Bytes())
	for k, v := range map[string]float64{
		`sennit_http_requests_total{server="s3",method="GET",code="2xx"}`:   1,
		`sennit_http_requests_total{server="s3",method="other",code="2xx"}`: 2,
		`sennit_http_request_seconds_count{server="s3"}`:                    4,
		`sennit_http_request_seconds_bucket{server="s3",le="+Inf"}`:         4,
		`sennit_http_request_seconds_bucket{server="s3",le="60"}`:           4,
		`sennit_http_request_seconds_count{server="ui"}`:                    0,
		`sennit_http_requests_in_flight{server="s3"}`:                       0,
		`sennit_http_received_bytes_total{server="s3"}`:                     3,
		`sennit_http_sent_bytes_total{server="s3"}`:                         20,
	} {
		if x, ok := got[k]; !ok || x != v {
			t.Errorf("%s is %v (%v), not %v", k, x, ok, v)
		}
	}
}

func TestProcess(t *testing.T) {
	timing.Of("query test").Since(time.Now().Add(-time.Second))
	w := &Writer{}
	Process(w, []string{"master", "s3"})
	Traffic(w, &meta.Traffic{Read: 4})
	Master(w, &MasterState{Active: true, Changes: 3})
	got := parse(t, w.Bytes())
	for _, k := range []string{`sennit_role{role="s3"}`, `sennit_operations_total{op="query test"}`, "go_goroutines", "go_memstats_heap_alloc_bytes", "go_memstats_sys_bytes",
		"process_start_time_seconds", "process_cpu_seconds_total", "sennit_master_active", `sennit_chunks_bytes_total{what="read"}`} {
		if got[k] <= 0 {
			t.Errorf("%s is %v", k, got[k])
		}
	}
}
