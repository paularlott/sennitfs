package master_test

import (
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/watch"
)

func (l *lab) active() int {
	for i, r := range l.masters {
		if _, ok := r.m.Node().Active(); ok {
			return i
		}
	}
	return -1
}

// While the active master hands over again and again, one client changes files and
// others that keep things in memory read them. What was acknowledged to one has
// to be what the others see from then on.
func TestHandOver(t *testing.T) {
	l := newLab(t, 3, 2)
	keeping := func(name string) *client.Client {
		c := client.New(client.Config{Cluster: l.remote(), Gateway: name, Kind: "test", Patience: 40 * time.Second, Remember: 16 << 20, RememberMin: 1 << 20, RememberAge: time.Minute})
		t.Cleanup(func() { c.Close() })
		return c
	}
	w, readers := keeping("w"), []*client.Client{keeping("r1"), keeping("r2")}
	if _, err := w.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 2}); err != nil {
		t.Fatal(err)
	}
	const files = 4
	var done [files]atomic.Int64
	for i := range files {
		put(t, w, "f"+strconv.Itoa(i), "0")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	end := make(chan string, 1+len(readers))
	var writes, reads, handed atomic.Int64
	var longest time.Duration
	go func() {
		for n := int64(1); ctx.Err() == nil; n++ {
			i, began := int(n%files), time.Now()
			if err := putIn(t.Context(), w, "files", "f"+strconv.Itoa(i), strconv.FormatInt(n, 10)); err != nil {
				end <- "writing: " + err.Error()
				return
			}
			longest = max(longest, time.Since(began))
			done[i].Store(n)
			writes.Add(1)
		}
		end <- ""
	}()
	for _, r := range readers {
		go func() {
			for n := 0; ctx.Err() == nil; n++ {
				i := n % files
				least := done[i].Load()
				s, err := getFrom(t.Context(), r, "files", "f"+strconv.Itoa(i))
				if got, _ := strconv.ParseInt(s, 10, 64); err != nil || got < least {
					end <- fmt.Sprintf("f%d is %q, but %d was acknowledged before (%v)", i, s, least, err)
					return
				}
				reads.Add(1)
			}
			end <- ""
		}()
	}
	for ctx.Err() == nil {
		time.Sleep(150 * time.Millisecond)
		if i := l.active(); i >= 0 {
			l.masters[i].m.Leave()
			handed.Add(1)
		}
	}
	for range 1 + len(readers) {
		if s := <-end; s != "" {
			t.Error(s)
		}
	}
	t.Logf("%d hand-overs, %d writes, %d reads, the longest write %v", handed.Load(), writes.Load(), reads.Load(), longest)
	if handed.Load() < 20 || writes.Load() < 100 {
		t.Error("that isn't enough to say anything")
	}
}

// What one is told that doesn't fit the log is no reason not to wait for leases
// that others may have been given.
func TestHandOverStale(t *testing.T) {
	l := newLab(t, 3, 1)
	c := l.client("c")
	l.wait("a bucket", func() bool {
		_, err := c.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 1})
		return err == nil || meta.CodeOf(err) == meta.Exists
	})
	at := l.masters[l.active()].m.Node().Status().Last
	put(t, c, "x", "1") // so the log has gone on since
	to := (l.active() + 1) % 3
	began := time.Now()
	if err := l.caller().Call(t.Context(), l.peers[to].Addr, "/master/takeover", &struct {
		Last     mlog.Position
		Watchers []watch.Passed
	}{Last: at}, nil); err != nil {
		t.Fatal(err)
	}
	if l.active() != to {
		t.Fatalf("%d is active, not %d", l.active(), to)
	}
	put(t, c, "x", "2")
	if d := time.Since(began); d < watch.Over {
		t.Fatalf("a change after only %v", d)
	}
}
