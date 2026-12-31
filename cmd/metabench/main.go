// Command metabench makes many small files on one master, through its real log
// and state but with no network, and shows what that writes to the disk.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io/fs"
	"log"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/paularlott/cli"
	"golang.org/x/sys/unix"

	"github.com/paularlott/sennitfs/internal/command"
	"github.com/paularlott/sennitfs/internal/logstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
)

type device struct{ bytes, flushes uint64 }

func readDevice(sys string) (d device) {
	b, err := os.ReadFile(sys + "/stat")
	check(err)
	var f [17]uint64
	for i, x := range strings.Fields(string(b)) {
		fmt.Sscan(x, &f[i])
	}
	return device{f[6] * 512, f[15]}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func onDisk(dir string) (n int64) {
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil {
			if fi, err := d.Info(); err == nil {
				n += fi.Sys().(*syscall.Stat_t).Blocks * 512
			}
		}
		return nil
	})
	return n
}

func main() {
	command.Main(context.Background(), &cli.Command{
		Name:        "metabench",
		Usage:       "Measure one master's log and state on a disk",
		Description: "It makes many small files through them with no network. What it writes stays in the directory.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "dir", Required: true, Usage: "where to write"},
			&cli.StringFlag{Name: "device", Required: true, Usage: "where the block device's counts are, such as /sys/block/loop3"},
			&cli.IntFlag{Name: "files", DefaultValue: 1_000_000, Usage: "how many to make"},
			&cli.IntFlag{Name: "batch", DefaultValue: 64, Usage: "requests answered together, as many clients cause"},
			&cli.DurationFlag{Name: "flush", DefaultValue: time.Second, Usage: "flush_every, such as 1s, or 0s to flush before each answer"},
			&cli.IntFlag{Name: "steps", DefaultValue: 5, Usage: "lines to print"},
		},
		Run: run,
	})
}

func run(_ context.Context, cmd *cli.Command) error {
	dir, sys := cmd.GetString("dir"), cmd.GetString("device")
	files, batch, steps := cmd.GetInt("files"), cmd.GetInt("batch"), cmd.GetInt("steps")
	store, err := logstore.Open(filepath.Join(dir, "log"), logstore.Options{Every: cmd.GetDuration("flush"), MinFree: 1})
	check(err)
	state, err := meta.Open(filepath.Join(dir, "state"), 0, nil)
	check(err)
	index := uint64(0)
	apply := func(cmds ...*meta.Command) []any {
		es := make([]mlog.Entry, len(cmds))
		for i, c := range cmds {
			index++
			c.Now = time.Now().UnixNano()
			es[i] = mlog.Entry{Index: index, Epoch: 64, Data: meta.Encode(c)}
		}
		check(store.Append(es))
		res, err := state.Apply(es)
		check(err)
		for _, r := range res {
			if e := r.(*meta.Reply).Err; e != nil {
				log.Fatal(e)
			}
		}
		if index%20000 < uint64(len(cmds)) && index > 40000 {
			check(state.Sync())
			check(store.Compact(index - 20000))
		}
		return res
	}
	hour := int64(time.Hour)
	apply(meta.NewCommand("init", &meta.Init{ChunkSize: 1 << 20, Timing: meta.Timing{Ticket: hour, Unused: 24 * hour, Session: hour, Removed: hour, Build: hour}}))
	servers := []string{"node1", "node2", "node3", "node4"}
	disks := []string{"6d1b2c1e-5d5c-4c54-9a53-000000000001", "6d1b2c1e-5d5c-4c54-9a53-000000000002", "6d1b2c1e-5d5c-4c54-9a53-000000000003", "6d1b2c1e-5d5c-4c54-9a53-000000000004"}
	for i, s := range servers {
		apply(meta.NewCommand("server-put", &meta.PutServer{Server: meta.Server{ID: s, Machine: s, Addr: s, Disks: []meta.Disk{{ID: disks[i]}}}}))
	}
	apply(meta.NewCommand("bucket-create", &meta.CreateBucket{Name: "files", Copies: 2, FileMode: 0644, DirMode: 0755}))
	var ses meta.Session
	check(meta.Decode(apply(meta.NewCommand("session-open", &meta.OpenSession{Gateway: "g", Kind: "s3"}))[0].(*meta.Reply).Body, &ses))

	fmt.Printf("| Files | Files/s | Batch, ms: middle, 99%%, longest | Written, bytes/file | Flushes per 1000 files | Kept, bytes/file | Memory, MiB |\n| --- | --- | --- | --- | --- | --- | --- |\n")
	was, begun := readDevice(sys), time.Now()
	var took []time.Duration
	seq, last := uint64(0), 0
	for n := 0; n < files; {
		cmds := make([]*meta.Command, batch)
		for i := range cmds {
			var id [8]byte
			binary.BigEndian.PutUint64(id[:], uint64(n))
			h := meta.Hash(sha256.Sum256(id[:]))
			a := n % 4
			b := (a + 1 + n/4%3) % 4
			r := []meta.Receipt{{Hash: h, Copy: meta.Copy{Server: servers[a], Disk: disks[a]}}, {Hash: h, Copy: meta.Copy{Server: servers[b], Disk: disks[b]}}}
			rand.Read(r[0].Copy.Stamp[:])
			rand.Read(r[1].Copy.Stamp[:])
			c := meta.NewCommand("put-object", &meta.PutObject{Bucket: "files", Path: fmt.Sprintf("data/%04d/%03d/document-%d.pdf", n/1000000, n/1000%1000, n),
				Pieces: []meta.Piece{{Hash: h, Size: 20000}}, Size: 20000, Receipts: r, Ticket: time.Now().UnixNano(), ETag: fmt.Sprintf("%x", h[:16])})
			seq++
			c.Session, c.Seq, c.Done = ses.ID, seq, seq-min(seq, uint64(batch))
			cmds[i] = c
			n++
		}
		t := time.Now()
		apply(cmds...)
		took = append(took, time.Since(t))
		if n-last >= files/steps {
			unix.Sync()
			now := readDevice(sys)
			slices.Sort(took)
			at := func(q float64) float64 { return float64(took[int(q*float64(len(took)-1))].Microseconds()) / 1000 }
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			k := float64(n - last)
			fmt.Printf("| %d | %.0f | %.1f, %.1f, %.0f | %.0f | %.1f | %.0f | %d |\n", n, k/time.Since(begun).Seconds(), at(.5), at(.99), at(1),
				float64(now.bytes-was.bytes)/k, float64(now.flushes-was.flushes)/k*1000, float64(onDisk(dir))/float64(n), m.Sys>>20)
			was, begun, last, took = readDevice(sys), time.Now(), n, took[:0]
		}
	}

	// Files anywhere, as reading them asks for.
	t := time.Now()
	const looks = 20000
	for range looks {
		n := mrand.IntN(files)
		check(state.View(func(v *meta.View) error {
			_, err := v.Path("files", fmt.Sprintf("data/%04d/%03d/document-%d.pdf", n/1000000, n/1000%1000, n))
			return err
		}))
	}
	fmt.Printf("\nLooking up a file by its path: %.0f us\n", float64(time.Since(t).Microseconds())/looks)
	t = time.Now()
	count := 0
	check(state.View(func(v *meta.View) error {
		var after *meta.Hash
		for {
			l := v.Chunks(after, 1000)
			count += len(l)
			if len(l) < 1000 {
				return nil
			}
			after = &l[len(l)-1].Hash
		}
	}))
	fmt.Printf("Going through all %d chunks: %.1f s\n", count, time.Since(t).Seconds())
	was = readDevice(sys)
	t = time.Now()
	check(state.Close())
	check(store.Close())
	unix.Sync()
	fmt.Printf("Closing: %.1f s, %d MiB written\n", time.Since(t).Seconds(), (readDevice(sys).bytes-was.bytes)>>20)
	t = time.Now()
	state, err = meta.Open(filepath.Join(dir, "state"), 0, nil)
	check(err)
	fmt.Printf("Opening: %.2f s, at entry %d of %d\n", time.Since(t).Seconds(), state.Applied().Index, index)
	check(state.Close())
	return nil
}
