// Command clients measures what many clients cost: it connects that many to a
// running cluster, each with a folder in memory, and has one change files there.
//
//	go run ./test/clients --config .dev/mount.toml --bucket demo --clients 1000
//
// Some of them can be made to hang: they stay connected and take in nothing.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "FAILED:", err)
		os.Exit(1)
	}
}

// hanging is a cluster whose reports don't arrive once it hangs, though they were
// asked for.
type hanging struct {
	*wire.Remote
	hangs *atomic.Bool
}

func (h hanging) Watch(ctx context.Context, w *meta.Watch) (*meta.Watched, error) {
	r, err := h.Remote.Watch(ctx, w)
	if h.hangs.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r, err
}

func run() error {
	config, bucket := flag.String("config", "", "configuration of a mount"), flag.String("bucket", "demo", "bucket to make a folder in")
	n, hang := flag.Int("clients", 100, "clients besides the one that changes files"), flag.Int("hang", 0, "how many of them hang")
	idle := flag.Duration("idle", 0, "do nothing for so long first, to see what that costs the masters")
	each := flag.Duration("for", 5*time.Second, "how long to measure each thing")
	flag.Parse()
	c, err := app.Load(*config)
	if err != nil {
		return err
	}
	ctx := context.Background()
	var hangs atomic.Bool
	connect := func(name string, hang bool) (*client.Client, error) {
		r, err := c.Remote()
		if err != nil {
			return nil, err
		}
		x := client.Config{Cluster: r, Gateway: fmt.Sprintf("clients-%d-%s", os.Getpid(), name), Kind: "test", Patience: 30 * time.Second, Remember: 16 << 20}
		if hang {
			x.Cluster = hanging{r, &hangs}
		}
		return client.New(x), nil
	}
	w, err := connect("writer", false)
	if err != nil {
		return err
	}
	defer w.Close()
	b, err := w.Bucket(ctx, *bucket)
	if err != nil {
		return err
	}
	dir, err := w.Make(ctx, &meta.Make{Parent: b.Root, Name: fmt.Sprint("clients-", os.Getpid()), Kind: meta.Dir, Mode: 0755})
	if err != nil {
		return err
	}
	defer func() {
		for f := range 64 {
			w.Remove(ctx, dir.Ino, fmt.Sprint("f", f), false)
		}
		w.Remove(ctx, b.Root, dir.Name, true)
	}()
	var files []uint64
	for f := range 64 {
		i, err := w.Make(ctx, &meta.Make{Parent: dir.Ino, Name: fmt.Sprint("f", f), Kind: meta.File, Mode: 0644})
		if err != nil {
			return err
		}
		files = append(files, i.Ino)
	}
	all := make([]*client.Client, *n)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 32)
	var failed atomic.Int64
	for x := range all {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			cl, err := connect(fmt.Sprint(x), x < *hang)
			if err != nil {
				failed.Add(1)
				return
			}
			all[x] = cl
			for range 100 { // until it has it in memory
				cl.ReadDir(ctx, dir.Ino, "", 1000)
				if cl.Remembered(files[0]) != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			failed.Add(1)
		})
	}
	wg.Wait()
	defer func() {
		for _, cl := range all {
			if cl != nil {
				wg.Go(func() { cl.Close() })
			}
		}
		wg.Wait()
	}()
	if failed.Load() > 0 {
		return fmt.Errorf("%d clients didn't get ready", failed.Load())
	}
	if *idle > 0 {
		fmt.Println("idle now")
		time.Sleep(*idle)
		fmt.Println("idle no more")
	}
	change := func(f int, v uint32) error {
		m := v & 0777
		_, err := w.SetAttr(ctx, &meta.SetAttr{Ino: files[f], Attrs: meta.Attrs{Mode: &m}})
		return err
	}
	hangs.Store(true)
	for _, at := range []int{1, 32} {
		var mu sync.Mutex
		var took []time.Duration
		end := time.Now().Add(*each)
		for g := range at {
			wg.Go(func() {
				for v := uint32(1); time.Now().Before(end); v++ {
					t := time.Now()
					if err := change(g, v); err != nil {
						failed.Add(1)
						return
					}
					mu.Lock()
					took = append(took, time.Since(t))
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if failed.Load() > 0 || len(took) == 0 {
			return fmt.Errorf("changes failed")
		}
		slices.Sort(took)
		fmt.Printf("%d clients, %d of them hang, %2d changes at once: %6.0f a second, half within %v, longest %v\n", *n, *hang, at,
			float64(len(took))/each.Seconds(), took[len(took)/2].Round(10*time.Microsecond), took[len(took)-1].Round(10*time.Microsecond))
	}
	// How long until all have heard of one change.
	var worst, sum time.Duration
	const rounds = 20
	for r := range rounds {
		v := uint32(0o200 + r)
		t := time.Now()
		if err := change(40, v); err != nil {
			return err
		}
		for _, cl := range all[*hang:] {
			for i := cl.Remembered(files[40]); i != nil && i.Mode != v&0777; i = cl.Remembered(files[40]) {
				if time.Since(t) > 10*time.Second {
					return fmt.Errorf("one never heard")
				}
				time.Sleep(50 * time.Microsecond)
			}
		}
		for _, cl := range all[*hang:] { // has it in memory for the next
			wg.Go(func() { slots <- struct{}{}; cl.Inode(ctx, files[40]); <-slots })
		}
		d := time.Since(t)
		wg.Wait()
		sum, worst = sum+d, max(worst, d)
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Printf("%d clients: all knew of a change after %v, at most %v\n", *n, (sum / rounds).Round(10*time.Microsecond), worst.Round(10*time.Microsecond))
	return nil
}
