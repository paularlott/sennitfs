// Command demo runs the web UI against a cluster held in memory, to look at.
//
//	go run ./internal/ui/demo            all is well, but for one drained server
//	go run ./internal/ui/demo -trouble   lost chunks, a server and a master down
//
// Sign in with the password "demodemo". Send it SIGUSR1 to make the cluster stop
// answering status requests, and again to have it answer.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/clienttest"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/ui"
)

const chunk = 4096

// cluster dresses up the status, which in clienttest says little.
type cluster struct {
	*clienttest.Cluster
	trouble bool
	silent  atomic.Bool
	asked   atomic.Bool // to even out the disks

	mu    sync.Mutex
	begun time.Time
	last  time.Time
	done  [4]meta.Traffic // made up, as is all of the status
	work  meta.Work
}

// move adds to the counters what a busy cluster would.
func (c *cluster) move() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.last.IsZero() {
		c.begun, c.last = now, now
	}
	d, at := now.Sub(c.last).Seconds(), now.Sub(c.begun).Seconds()
	c.last = now
	for i := range c.done {
		t, wave := &c.done[i], 1+0.6*math.Sin(at/17+float64(i)/3)+0.25*rand.Float64()
		t.Instance, t.Uptime = "demo", int64(now.Sub(c.begun))+1
		t.Read += uint64(d * wave * 38e6)
		t.Reads += uint64(d * wave * 640)
		t.Writes += uint64(d * (1 + math.Sin(at/41)) * 210)
		t.Written += uint64(d * (1 + math.Sin(at/41)) * 21e6 * (0.9 + 0.2*rand.Float64()))
		if int(at)%90 > 55 {
			t.Copied += uint64(d * 14e6)
		}
	}
	c.work.Instance, c.work.Uptime = "demo", int64(now.Sub(c.begun))+1
	c.work.Queries += uint64(d * 900 * (1 + 0.5*math.Sin(at/17)))
	c.work.Changes += uint64(d * 260 * (1 + math.Sin(at/41)))
}

func (c *cluster) Query(ctx context.Context, q *meta.Query) (*meta.Answer, error) {
	if q.Name == "balance" {
		var b meta.QBalance
		err := meta.Decode(q.Body, &b)
		c.asked.Store(b.On)
		return &meta.Answer{Body: meta.Encode(struct{}{})}, err
	}
	if q.Name != "status" {
		return c.Cluster.Query(ctx, q)
	}
	if c.silent.Load() {
		return nil, &meta.Error{Code: meta.Unavailable, Text: "no master is active"}
	}
	a, err := c.Cluster.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	var st meta.Status
	if err := meta.Decode(a.Body, &st); err != nil {
		return nil, err
	}
	c.move()
	st.Work, st.Locked = c.work, 12
	st.Masters = []meta.MasterStatus{
		{ID: "m1", Addr: "10.0.0.11:7000", Second: "10.1.0.11:7000", Mode: "active", Epoch: 195, LastIndex: 48213, Applied: 48213, Reachable: true},
		{ID: "m2", Addr: "10.0.0.12:7000", Second: "10.1.0.12:7000", Mode: "following", Epoch: 195, LastIndex: 48213, Applied: 48210, Reachable: true, SecondsSinceSeen: 0.2},
		{ID: "m3", Addr: "10.0.0.13:7000", Mode: "following", Epoch: 195, LastIndex: 48209, Applied: 48209, Reachable: true, SecondsSinceSeen: 0.3},
	}
	st.Balance = meta.BalanceStatus{Asked: c.asked.Load(), Moving: c.asked.Load(), Left: 184e9, Ended: time.Now().Add(-time.Minute).UnixNano(), Stuck: true}
	st.Repair = meta.RepairStatus{Scanned: 812345, LastRound: time.Now().Add(-40 * time.Second).UnixNano(), Unused: 214, Misplaced: 512, Archived: 90211, CopiesMade: 1302, CopiesCut: 96}
	for n := range st.Servers {
		s := &st.Servers[n]
		s.Traffic = c.done[n]
		s.Addr = fmt.Sprintf("10.0.0.%d:7100", 21+n)
		if n < 2 {
			s.Second = fmt.Sprintf("10.1.0.%d:7100", 21+n)
		}
		s.DiskStats = []meta.DiskStatus{{ID: s.Disks[0].ID, Path: "/srv/sennitfs/disk1", Total: 2e12, Free: uint64(2e12) - uint64(n+3)*137e9, Used: uint64(n+3) * 130e9, Chunks: uint64(c.Stored(s.ID)), Up: true, Reads: 655, Writes: 148}}
	}
	st.Servers[1].DiskStats = append(st.Servers[1].DiskStats, meta.DiskStatus{ID: "disk-s2b", Path: "/srv/sennitfs/disk2", Total: 1e12, Free: 60e9, Used: 900e9, Chunks: 88000, Up: true, Reads: 12, Writes: 3})
	for _, s := range st.Servers {
		for _, d := range s.DiskStats {
			if slices.Contains(s.DrainDisks, d.ID) {
				st.Balance.Drains = append(st.Balance.Drains, meta.Drain{Server: s.ID, Disk: d.Path, Left: 41230, Known: true})
			}
		}
	}
	st.Members = []meta.MemberStatus{
		{ID: "gw1-s3", Role: "s3", Addr: "10.0.0.31:9000", State: "Alive"},
		{ID: "gw1-nfs", Role: "nfs", Addr: "10.0.0.31:2049", State: "Alive"},
		{ID: "s1", Role: "chunks", Addr: "10.0.0.21:7000", State: "Alive"}, // has its place above
	}
	if c.trouble {
		st.Masters[2] = meta.MasterStatus{ID: "m3", Addr: "10.0.0.13:7000", Mode: "following", Epoch: 130, LastIndex: 40100, Applied: 40100, SecondsSinceSeen: 734}
		st.Servers[2].Up, st.Servers[2].DownFor = false, 734
		st.Servers[0].DiskStats[0].Error, st.Servers[0].DiskStats[0].Up = "input/output error", false
		st.Repair.Under, st.Repair.Lost, st.Repair.Repairing, st.Repair.Over = 1841, 2, 4, 3
		st.Repair.LostExamples = []string{strings.Repeat("9f86d081884c7d65", 4), strings.Repeat("60303ae22b998861", 4)}
		st.Members[1].State = "Suspect"
		ago := func(d time.Duration) int64 { return time.Now().Add(-d).UnixNano() }
		st.AlertsAt = ago(0)
		st.Alerts = []meta.Alert{
			{Key: "server/s3", Kind: "server", Level: meta.AlertBad, Since: ago(734 * time.Second), Raised: ago(600 * time.Second)},
			{Key: "copies/", Kind: "copies", Level: meta.AlertBad, Since: ago(700 * time.Second)},
			{Key: "quota/media", Kind: "quota", Level: meta.AlertWarn, Text: "Bucket media has 93% of its quota of 5.0 GB.", Since: ago(5 * time.Hour), Raised: ago(4 * time.Hour)},
			{Key: "snapshot/media", Kind: "snapshot", Level: meta.AlertWarn, Text: "The scheduled snapshot of bucket media can't be made: too many.", Since: ago(50 * time.Hour), Raised: ago(49 * time.Hour)},
		}
	}
	return &meta.Answer{Body: meta.Encode(&st)}, nil
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18099", "where to listen")
	trouble := flag.Bool("trouble", false, "show a cluster with problems")
	flag.Parse()
	if err := run(*addr, *trouble); err != nil {
		log.Fatal(err)
	}
}

func run(addr string, trouble bool) error {
	dir, err := os.MkdirTemp("", "sennit-ui-demo")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	mem, err := clienttest.New(dir, 4, chunk)
	if err != nil {
		return err
	}
	defer mem.State.Close()
	c := &cluster{Cluster: mem, trouble: trouble}
	cl := client.New(client.Config{Cluster: c, Gateway: "demo-ui", Kind: "ui", Patience: 5 * time.Second})
	defer cl.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := seed(ctx, cl); err != nil {
		return err
	}
	if err := cl.DrainServer(ctx, "s4", true); err != nil {
		return err
	}

	usr := make(chan os.Signal, 1)
	signal.Notify(usr, syscall.SIGUSR1)
	go func() {
		for range usr {
			c.silent.Store(!c.silent.Load())
			log.Print("status answers: ", !c.silent.Load())
		}
	}()

	srv := &http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second,
		Handler: ui.New(cl, ui.Options{Context: ctx, Every: time.Second, Password: "demodemo", Logger: slog.Default()})}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	log.Printf("http://%s  user: admin  password: demodemo", addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func seed(ctx context.Context, cl *client.Client) error {
	for id, tag := range map[string]string{"s1": "ssd", "s2": "ssd", "s3": "hdd", "s4": "hdd"} {
		for _, r := range []meta.TagServer{{ID: id, Add: []string{"dc=mel"}}, {ID: id, Disk: "disk-" + id, Add: []string{tag}}} {
			if err := cl.TagServer(ctx, &r); err != nil {
				return err
			}
		}
	}
	buckets := []meta.CreateBucket{
		{Name: "backups", Copies: 3, Groups: []meta.Group{{N: 2, Any: [][]string{{"ssd"}}}, {N: 1, Any: [][]string{{"dc=mel", "hdd"}}}},
			Archive: &meta.Archiving{Groups: []meta.Group{{N: 3, Any: [][]string{{"hdd"}}}}}},
		{Name: "media", Copies: 2, Quota: 5e9, Posix: true, UID: 1000, GID: 1000, Versioned: true},
		{Name: "scratch", Copies: 1, UID: 1000, GID: 100, FileMode: 0664, DirMode: 02775},
	}
	for _, b := range buckets {
		if _, err := cl.CreateBucket(ctx, &b); err != nil {
			return err
		}
	}
	files := []struct {
		bucket, path string
		size         int
	}{
		{"media", "photos/2026/harbour.jpg", 48_211},
		{"media", "photos/2026/rigging detail.jpg", 30_870},
		{"media", "photos/readme.txt", 120},
		{"media", "music/shanty.flac", 210_000},
		{"media", "notes.txt", 2_048},
		{"media", "Ünïcode – ñame.txt", 33},
		{"media", `<img src=x onerror=alert(1)>.txt`, 12},
		{"media", "right‮gpj.exe", 12},
		{"media", "a-very-long-file-name-that-goes-on-and-on-without-any-space-to-break-it-at-all-so-the-layout-has-to-cope-with-it.tar.gz", 9000},
		{"backups", "db/2026-12-27.dump", 300_000},
		{"backups", "db/2026-12-28.dump", 310_000},
	}
	for _, f := range files {
		b, err := cl.Bucket(ctx, f.bucket)
		if err != nil {
			return err
		}
		x, err := cl.Build(ctx, b, bytes.NewReader(bytes.Repeat([]byte("sennit "), f.size/7+1)[:f.size]), false)
		if err != nil {
			return err
		}
		if _, err := cl.Put(ctx, &meta.PutObject{Bucket: f.bucket, Path: f.path, ETag: x.ETag(), UID: 1000, GID: 1000}, x); err != nil {
			return fmt.Errorf("%s: %w", f.path, err)
		}
	}
	rules := []meta.SnapRule{{Every: int64(time.Hour), Keep: int64(48 * time.Hour)}, {Every: int64(24 * time.Hour), Keep: int64(30 * 24 * time.Hour), Lock: true}}
	if _, err := cl.SetSnapshots(ctx, &meta.SetSnapshots{Bucket: "media", Rules: &rules}); err != nil {
		return err
	}
	if _, err := cl.SetLifecycle(ctx, "media", []meta.LifeRule{{ID: "rule-1", Prefix: "tmp/", Days: 30, Uploads: 7}, {ID: "rule-2", OldDays: 90, OldKeep: 3}}); err != nil {
		return err
	}
	for name, keep := range map[string]time.Duration{"before-cleanup": 0, time.Now().Format("2006-01-02_1504"): 48 * time.Hour} {
		if _, err := cl.TakeSnapshot(ctx, &meta.TakeSnapshot{Bucket: "media", Name: name, Keep: int64(keep), Lock: keep > 0}); err != nil {
			return err
		}
	}
	if err := cl.RemoveObject(ctx, &meta.RemoveObject{Bucket: "media", Path: "photos/readme.txt"}); err != nil {
		return err
	}
	users := []meta.User{
		{Name: "admin", Admin: true},
		{Name: "backup job", UID: 1000, GIDs: []uint32{1000, 50}, Grants: []meta.Grant{{Bucket: "backups", Write: true}}, Mounts: []meta.Grant{{Bucket: "backups"}, {Bucket: "media", Write: true}}},
		{Name: "viewer", UID: 1001, GIDs: []uint32{1001}, UI: meta.UIRead, Grants: []meta.Grant{{Bucket: "media"}}},
		{Name: "media player", Mounts: []meta.Grant{{Bucket: "media"}, {Bucket: "scratch", Write: true}}},
	}
	for _, u := range users {
		if _, err := cl.PutAccount(ctx, u, "", map[string]string{"viewer": "only looking"}[u.Name], false); err != nil {
			return err
		}
	}
	return nil
}
