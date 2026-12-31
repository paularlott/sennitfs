// Command chunkbench compares the two kinds of chunk store in a directory. It
// makes one of its own inside, uses up to about 5 GB, and removes it after.
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/paularlott/cli"
	"golang.org/x/sys/unix"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/command"
)

const (
	kib = 1 << 10
	mib = 1 << 20
)

// kinds has the one there is. Others were compared before: docs/benchmarks.md.
var kinds = []string{"packs"}

// chunk is content that can be made again: the same random bytes for all, with
// a number of its own in front.
type chunk struct {
	n    uint64
	size int
	hash chunkstore.Hash
}

var (
	noise  = make([]byte, chunkstore.MaxSize)
	nextN  atomic.Uint64
	silent = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
)

func (c chunk) data(buf []byte) []byte {
	buf = append(buf[:0], noise[:c.size]...)
	binary.LittleEndian.PutUint64(buf, c.n)
	return buf
}

// makeChunks hashes them ahead, so that it isn't timed.
func makeChunks(count, size int) []chunk {
	out := make([]chunk, count)
	parallel(8, count, func(buf []byte, i int) {
		c := chunk{n: nextN.Add(1), size: size}
		c.hash = chunkstore.Sum(c.data(buf))
		out[i] = c
	})
	return out
}

// parallel calls fn for 0 to n-1 from some goroutines and returns how long each
// call took, sorted.
func parallel(workers, n int, fn func(buf []byte, i int)) []time.Duration {
	took := make([]time.Duration, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			buf := make([]byte, 0, chunkstore.MaxSize)
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				t := time.Now()
				fn(buf, i)
				took[i] = time.Since(t)
			}
		})
	}
	wg.Wait()
	slices.Sort(took)
	return took
}

var clean = func() {} // removes the test directory

func check(err error) {
	if err != nil {
		clean()
		log.Fatal(err)
	}
}

func at(d []time.Duration, q float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	return d[min(len(d)-1, int(q*float64(len(d))))]
}

func ms(d time.Duration) string { return fmt.Sprintf("%.2f", float64(d.Microseconds())/1000) }

func rate(bytes int, d time.Duration) string {
	return fmt.Sprintf("%.0f", float64(bytes)/mib/d.Seconds())
}

func row(cells ...any) {
	s := make([]string, len(cells))
	for i, c := range cells {
		s[i] = fmt.Sprint(c)
	}
	fmt.Println("| " + strings.Join(s, " | ") + " |")
}

func header(title string, cells ...any) {
	fmt.Printf("\n%s\n\n", title)
	row(cells...)
	row(slices.Repeat([]any{"---"}, len(cells))...)
}

func open(dir, _ string, sync bool) chunkstore.Store {
	every := time.Second
	if sync {
		every = 0
	}
	s, err := chunkstore.Open(dir, chunkstore.Options{FlushEvery: every, Logger: silent})
	check(err)
	return s
}

func putAll(s chunkstore.Store, chunks []chunk, workers int) ([]chunkstore.Stamp, []time.Duration) {
	stamps := make([]chunkstore.Stamp, len(chunks))
	took := parallel(workers, len(chunks), func(buf []byte, i int) {
		st, err := s.Put(chunks[i].hash, chunks[i].data(buf))
		check(err)
		stamps[i] = st
	})
	return stamps, took
}

// settle lets what earlier tests wrote reach the disk.
func settle() {
	unix.Sync()
	time.Sleep(time.Second)
}

// onDisk is the space really taken.
func onDisk(dir string) (n int64) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			if fi, err := d.Info(); err == nil {
				n += fi.Sys().(*syscall.Stat_t).Blocks * 512
			}
		}
		return nil
	})
	return n
}

func benchPut(root string) {
	for _, sync := range []bool{false, true} {
		header(fmt.Sprintf("Put, sync %v. \"To disk\" includes closing, which syncs.", sync),
			"chunk", "writers", "kind", "MB/s", "MB/s to disk", "p50 ms", "p99 ms")
		total := 1024 * mib
		if sync {
			total = 256 * mib
		}
		for _, size := range []int{256 * kib, mib, 4 * mib} {
			for _, writers := range []int{1, 8} {
				for _, kind := range kinds {
					dir := filepath.Join(root, "put")
					chunks := makeChunks(total/size, size)
					s := open(dir, kind, sync)
					settle()
					start := time.Now()
					_, took := putAll(s, chunks, writers)
					acked := time.Since(start)
					check(s.Close())
					closed := time.Since(start)
					row(fmt.Sprintf("%d KiB", size/kib), writers, kind, rate(total, acked), rate(total, closed), ms(at(took, .5)), ms(at(took, .99)))
					check(os.RemoveAll(dir))
				}
			}
		}
	}
}

func benchGet(root string) {
	header("Get, random order, 2 GiB of 1 MiB chunks. First: "+evictNote, "readers", "kind", "first MB/s", "first p50 ms", "first p99 ms", "again MB/s", "again p50 ms", "again p99 ms")
	chunks := makeChunks(2048, mib)
	for _, kind := range kinds {
		dir := filepath.Join(root, "get-"+kind)
		s := open(dir, kind, false)
		putAll(s, chunks, 8)
		check(s.Close())
	}
	for _, readers := range []int{1, 8} {
		for _, kind := range kinds {
			dir := filepath.Join(root, "get-"+kind)
			settle()
			evict(dir)
			s := open(dir, kind, false)
			evict(dir) // opening reads some
			cells := []any{readers, kind}
			for range 2 {
				rand.Shuffle(len(chunks), func(i, j int) { chunks[i], chunks[j] = chunks[j], chunks[i] })
				start := time.Now()
				took := parallel(readers, len(chunks), func(_ []byte, i int) {
					_, err := s.Get(chunks[i].hash)
					check(err)
				})
				cells = append(cells, rate(len(chunks)*mib, time.Since(start)), ms(at(took, .5)), ms(at(took, .99)))
			}
			row(cells...)
			check(s.Close())
		}
	}
	for _, kind := range kinds {
		check(os.RemoveAll(filepath.Join(root, "get-"+kind)))
	}
}

func benchList(root string) {
	const count = 100_000
	header("100,000 chunks of 4 KiB. The list is read in pages of 1,000 right after opening.",
		"kind", "puts/s, 8 writers", "open ms", "list all ms", "content MiB", "on disk MiB")
	chunks := makeChunks(count, 4*kib)
	for _, kind := range kinds {
		dir := filepath.Join(root, "list")
		s := open(dir, kind, false)
		settle()
		start := time.Now()
		putAll(s, chunks, 8)
		puts := time.Since(start)
		check(s.Close())
		settle()
		evict(dir)
		start = time.Now()
		s = open(dir, kind, false)
		opened := time.Since(start)
		start = time.Now()
		n := 0
		for after := (chunkstore.Hash{}); ; {
			l, err := s.List(after, 1000)
			check(err)
			if len(l) == 0 {
				break
			}
			n += len(l)
			after = l[len(l)-1].Hash
		}
		listed := time.Since(start)
		if n != count {
			check(fmt.Errorf("%d listed", n))
		}
		check(s.Close())
		row(kind, fmt.Sprintf("%.0f", count/puts.Seconds()), opened.Milliseconds(), listed.Milliseconds(), count*4/1024, onDisk(dir)/mib)
		check(os.RemoveAll(dir))
	}
}

// load reads all the time with 2 goroutines and stores 50 chunks a second, and
// returns a function that ends it.
func load(s chunkstore.Store, live []chunk, fresh <-chan chunk) (stop func() (gets float64, get, put []time.Duration)) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var get, put []time.Duration
	start := time.Now()
	for range 2 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				c := live[rand.IntN(len(live))]
				t := time.Now()
				_, err := s.Get(c.hash)
				d := time.Since(t)
				check(err)
				mu.Lock()
				get = append(get, d)
				mu.Unlock()
			}
		})
	}
	wg.Go(func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		buf := make([]byte, 0, mib)
		for {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			select {
			case c := <-fresh:
				b := c.data(buf)
				t := time.Now()
				_, err := s.Put(c.hash, b)
				d := time.Since(t)
				check(err)
				mu.Lock()
				put = append(put, d)
				mu.Unlock()
			default:
			}
		}
	})
	return func() (float64, []time.Duration, []time.Duration) {
		close(done)
		wg.Wait()
		secs := time.Since(start).Seconds()
		slices.Sort(get)
		slices.Sort(put)
		return float64(len(get)) * mib / 1e6 / secs, get, put
	}
}

func benchReclaim(root string) {
	for _, sync := range []bool{false, true} {
		header(fmt.Sprintf("Deleting half of 3 GiB at random, 1 MiB chunks, sync %v. Sizes in MiB.", sync),
			"kind", "content", "on disk", "deletes/s", "content after", "on disk after deleting", "after Reclaim", "Reclaim s")
		var slow [][]any
		for _, kind := range kinds {
			dir := filepath.Join(root, "reclaim")
			s := open(dir, kind, false) // filled without sync, to save time
			chunks := makeChunks(3072, mib)
			stamps, _ := putAll(s, chunks, 8)
			check(s.Close())
			s = open(dir, kind, sync)
			settle()
			full := onDisk(dir)
			order := rand.Perm(len(chunks))
			half := len(order) / 2
			start := time.Now()
			parallel(8, half, func(_ []byte, i int) { check(s.Delete(chunks[order[i]].hash, stamps[order[i]])) })
			deletes := time.Since(start)
			settle()
			deleted := onDisk(dir)
			var live []chunk
			for _, i := range order[half:] {
				live = append(live, chunks[i])
			}
			extra := makeChunks(600, mib)
			fresh := make(chan chunk, len(extra))
			for _, c := range extra {
				fresh <- c
			}
			stop := load(s, live, fresh)
			time.Sleep(4 * time.Second)
			g0, get0, put0 := stop()
			stop = load(s, live, fresh)
			start = time.Now()
			check(s.Reclaim(context.Background()))
			took := time.Since(start)
			g1, get1, put1 := stop()
			u, err := s.Usage()
			check(err)
			stored := len(put0) + len(put1)
			check(s.Close()) // cuts off what the file being written has too much
			after := onDisk(dir)
			row(kind, 3072, full/mib, fmt.Sprintf("%.0f", float64(half)/deletes.Seconds()), fmt.Sprintf("%d (%d new)", u.Used/mib, stored), deleted/mib, after/mib, fmt.Sprintf("%.2f", took.Seconds()))
			{
				slow = append(slow,
					[]any{kind, "before", fmt.Sprintf("%.0f", g0), ms(at(get0, .5)), ms(at(get0, .99)), ms(at(put0, .5)), ms(at(put0, .99)), ms(at(put0, 1))},
					[]any{kind, "during", fmt.Sprintf("%.0f", g1), ms(at(get1, .5)), ms(at(get1, .99)), ms(at(put1, .5)), ms(at(put1, .99)), ms(at(put1, 1))})
			}
			check(os.RemoveAll(dir))
		}
		header("Two readers and 50 puts/s, before and during that Reclaim.",
			"kind", "", "get MB/s", "get p50 ms", "get p99 ms", "put p50 ms", "put p99 ms", "put max ms")
		for _, r := range slow {
			row(r...)
		}
	}
}

func main() {
	log.SetFlags(0)
	command.Main(context.Background(), &cli.Command{
		Name:        "chunkbench",
		Usage:       "Measure the chunk store on a disk",
		Description: "It works in a directory of its own, which takes up to about 5 GB and is removed after.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "dir", DefaultValue: os.TempDir(), Usage: "where to make the test directory"},
			&cli.StringFlag{Name: "only", DefaultValue: "put,get,list,reclaim", Usage: "what to run, by comma: these and wear"},
			&cli.IntFlag{Name: "cpus", DefaultValue: 8, Usage: "CPU cores to use"},
			&cli.StringFlag{Name: "device", Usage: "for wear: where the block device's counts are, such as /sys/block/loop3"},
			&cli.IntFlag{Name: "small", DefaultValue: 800_000, Usage: "for wear: how many chunks of 4 KiB"},
		},
		Run: run,
	})
}

func run(_ context.Context, cmd *cli.Command) error {
	runtime.GOMAXPROCS(min(cmd.GetInt("cpus"), runtime.NumCPU()))

	root, err := os.MkdirTemp(cmd.GetString("dir"), "chunkbench-")
	if err != nil {
		return err
	}
	clean = sync.OnceFunc(func() {
		if err := os.RemoveAll(root); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Print(err)
		}
	})
	defer clean()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		clean()
		os.Exit(1)
	}()

	src := rand.NewChaCha8([32]byte{1})
	src.Read(noise)
	fmt.Printf("%s/%s, %d cores, %s\n", runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), time.Now().Format(time.DateTime))
	for _, b := range []struct {
		name string
		fn   func(string)
	}{{"put", benchPut}, {"get", benchGet}, {"list", benchList}, {"reclaim", benchReclaim},
		{"wear", func(root string) { benchWear(root, cmd.GetString("device"), cmd.GetInt("small"), 2000) }}} {
		if slices.Contains(strings.Split(cmd.GetString("only"), ","), b.name) {
			b.fn(root)
		}
	}
	return nil
}
