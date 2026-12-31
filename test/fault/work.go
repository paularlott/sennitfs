//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// value is what a path should have: a link's target and attributes, or a
// file's content. nil means nothing is there.
type value struct {
	target    string
	mode, uid uint32
	data      []byte
	file      bool
}

func (v *value) String() string {
	switch {
	case v == nil:
		return "nothing"
	case v.file:
		return fmt.Sprintf("file of %d bytes, mode %o, uid %d", len(v.data), v.mode, v.uid)
	}
	return fmt.Sprintf("link to %s, mode %o, uid %d", v.target, v.mode, v.uid)
}

func (v *value) equal(o *value) bool {
	if v == nil || o == nil {
		return v == nil && o == nil
	}
	return v.target == o.target && v.mode == o.mode && v.uid == o.uid && v.file == o.file && bytes.Equal(v.data, o.data)
}

// work is clients that write, each in a folder of its own, and remember what
// was acknowledged.
type work struct {
	c      *cluster
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	bucket *meta.Bucket
	who    []*worker

	acked, unknown, refused, reads, checked, races, cloned atomic.Int64
	bad                                                    atomic.Int64

	mu   sync.Mutex
	acks []time.Time
	race map[int][]string // who was told to have made it
}

type worker struct {
	w     *work
	id    int
	cl    *client.Client // that writes
	other *client.Client // that checks
	dir   uint64
	path  string
	r     *rand.Rand
	// known has what each name may be: one value, or more after a request whose
	// outcome was never learnt.
	known map[string][]*value
	next  int
	// clones of the folder have what was in it, or in the clone that is written
	// to since, when they were made. Nothing changes them.
	clones []*worker
}

func newWork(c *cluster) *work {
	w := &work{c: c, race: map[int][]string{}}
	w.ctx, w.cancel = context.WithCancel(context.Background())
	return w
}

func (w *work) client(name string) *client.Client {
	return w.clientBy(name, w.c.limited)
}

func (w *work) clientBy(name string, by *wire.Caller) *client.Client {
	return client.New(client.Config{Cluster: w.c.remote(by), Gateway: name, Kind: "test", Patience: 60 * time.Second, Logger: quiet, CacheBytes: 1 << 20})
}

func (w *work) fail(format string, a ...any) {
	w.bad.Add(1)
	w.c.say("FAILURE: "+format, a...)
}
func (w *work) failures() int { return int(w.bad.Load()) }

func (w *work) start() {
	cl := w.clientBy("setup", w.c.caller)
	b, err := cl.CreateBucket(w.ctx, &meta.CreateBucket{Name: "test", Copies: *copies, WriteCopies: *writes, ChunkSize: uint32(*chunk), FileMode: 0644, DirMode: 0755})
	must(err)
	w.bucket = b
	for i := range *workers {
		name := fmt.Sprintf("w%d", i)
		d, err := cl.Make(w.ctx, &meta.Make{Parent: b.Root, Name: name, Kind: meta.Dir, Mode: 0755})
		must(err)
		w.who = append(w.who, &worker{w: w, id: i, cl: w.client(name), other: w.client(name + "-reads"), dir: d.Ino, path: name,
			r: rand.New(rand.NewPCG(*seed, uint64(i))), known: map[string][]*value{}})
	}
	_, err = cl.Make(w.ctx, &meta.Make{Parent: b.Root, Name: "race", Kind: meta.Dir, Mode: 0755})
	must(err)
	cl.Close()
	for _, k := range w.who {
		w.wg.Go(k.run)
	}
}

func (w *work) stop() {
	w.cancel()
	w.wg.Wait()
}

func (w *work) ack() {
	w.acked.Add(1)
	w.mu.Lock()
	w.acks = append(w.acks, time.Now())
	w.mu.Unlock()
}

// longestGap is the longest time without any acknowledged write since t.
func (w *work) longestGap(t time.Time) (gap time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	last := t
	for _, a := range w.acks {
		if a.After(t) {
			gap = max(gap, a.Sub(last))
			last = a
		}
	}
	w.acks = nil
	return gap
}

// did records the outcome of changing a name to v.
func (k *worker) did(err error, what string, name string, v *value) {
	var u *client.Unknown
	switch {
	case err == nil:
		k.known[name] = []*value{v}
		k.w.ack()
	case errors.As(err, &u):
		k.w.unknown.Add(1)
		k.w.c.say("%s of %s/%s: %v", what, k.path, name, err)
		k.known[name] = append(k.known[name], v)
	case meta.CodeOf(err) == meta.Unavailable:
		k.w.refused.Add(1)
		k.known[name] = append(k.known[name], v)
	default:
		// Nobody else changes these names, so there is no good reason.
		k.w.fail("%s of %s/%s: %v", what, k.path, name, err)
	}
}

func random(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	if r.IntN(2) == 0 { // some that is stored compressed
		for i := 100; i < n; i++ {
			b[i] = b[i%100]
		}
	}
	return b
}

func ptr[T any](v T) *T { return &v }

func (k *worker) run() {
	ctx := context.Background() // each request is ended by its own patience
	for n := 0; k.w.ctx.Err() == nil && k.w.failures() == 0; n++ {
		var all, names []string // all, and those that are there for certain
		for x, v := range k.known {
			all = append(all, x)
			if len(v) == 1 && v[0] != nil {
				names = append(names, x)
			}
		}
		slices.Sort(all)
		slices.Sort(names)
		op := k.r.IntN(13)
		name := ""
		if len(names) == 0 {
			op = 0
		} else {
			name = names[k.r.IntN(len(names))]
			if len(names) > 60 && op < 4 {
				op = 5
			}
		}
		fresh := fmt.Sprintf("f%d", k.next)
		switch {
		case op < 2 || op < 4 && *chunks == 0:
			k.next++
			v := &value{target: fmt.Sprintf("%x", random(k.r, 20)), mode: 0777, uid: uint32(k.r.IntN(1000))}
			_, err := k.cl.Make(ctx, &meta.Make{Parent: k.dir, Name: fresh, Kind: meta.Symlink, Mode: v.mode, UID: v.uid, Target: v.target})
			k.known[fresh] = []*value{nil}
			k.did(err, "making", fresh, v)
		case op < 4: // a file, new or in place of what is there
			target := name
			if k.r.IntN(2) == 0 {
				target = fresh
				k.next++
				k.known[target] = []*value{nil}
			}
			var data []byte
			if k.r.IntN(4) == 0 {
				data = bytes.Repeat([]byte{byte(k.r.IntN(3))}, k.r.IntN(200<<10)) // the same chunks as others have
			} else {
				data = random(k.r, k.r.IntN(200<<10))
			}
			v := &value{mode: 0600, uid: uint32(k.r.IntN(1000)), data: data, file: true}
			b, err := k.cl.Build(ctx, k.w.bucket, bytes.NewReader(data), k.r.IntN(2) == 0)
			if err != nil {
				k.w.refused.Add(1)
				continue
			}
			_, err = k.cl.Put(ctx, &meta.PutObject{Bucket: "test", Path: k.path + "/" + target, Attrs: meta.Attrs{Mode: ptr(v.mode), UID: ptr(v.uid)}}, b)
			k.did(err, "putting", target, v)
		case op == 4:
			v := *k.known[name][0]
			v.uid = uint32(k.r.IntN(1000))
			if v.file { // a link's mode never changes
				v.mode = uint32(k.r.IntN(0o1000))
			}
			i, err := k.cl.Lookup(ctx, k.dir, name)
			if err != nil {
				if meta.CodeOf(err) != meta.Unavailable {
					k.w.fail("looking up %s/%s before changing it: %v", k.path, name, err)
				}
				continue
			}
			_, err = k.cl.SetAttr(ctx, &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Mode: &v.mode, UID: &v.uid}})
			k.did(err, "chmod", name, &v)
		case op == 5:
			k.did(k.cl.Remove(ctx, k.dir, name, false), "removing", name, nil)
		case op == 6:
			k.next++
			v := k.known[name][0]
			_, err := k.cl.Rename(ctx, &meta.Rename{FromParent: k.dir, FromName: name, ToParent: k.dir, ToName: fresh})
			k.known[fresh] = []*value{nil}
			k.did(err, "renaming to", fresh, v)
			if err == nil {
				k.known[name] = []*value{nil}
			} else {
				k.known[name] = append(k.known[name], nil)
			}
		case op == 7 && k.known[name][0].file: // write into it
			i, err := k.cl.Lookup(ctx, k.dir, name)
			if err != nil {
				continue
			}
			v := *k.known[name][0]
			// One of any size, or many small ones, which are kept on their own at
			// first where the chunks are large.
			times, most := 1, 80<<10
			if k.r.IntN(2) == 0 {
				times, most = k.r.IntN(60)+1, 3000
			}
			for range times {
				off, p := k.r.IntN(len(v.data)+1), random(k.r, k.r.IntN(most)+1)
				data := make([]byte, max(len(v.data), off+len(p)))
				copy(data, v.data)
				copy(data[off:], p)
				v.data = data
				if _, err = k.cl.WriteAt(ctx, i.Ino, []client.Span{{Off: int64(off), Data: p}}, 0); err != nil {
					break
				}
			}
			if err != nil {
				if c := meta.CodeOf(err); c != meta.Unavailable && !errors.As(err, new(*client.Unknown)) {
					k.w.fail("writing into %s/%s: %v", k.path, name, err)
				}
				// Some of it may have been written, so nothing is certain.
				k.w.unknown.Add(1)
				delete(k.known, name)
				continue
			}
			k.did(nil, "writing", name, &v)
		case op == 8:
			k.race(ctx, n)
		case op == 9:
			if len(k.clones) < 25 && k.r.IntN(3) == 0 {
				k.clone(ctx)
			} else if len(k.clones) > 0 {
				c := k.clones[k.r.IntN(len(k.clones))]
				for x := range c.known { // any of them
					c.check(ctx, x, false)
					break
				}
			}
		default:
			// Read one, through another client, and expect the newest.
			k.check(ctx, all[k.r.IntN(len(all))], false)
		}
		time.Sleep(time.Duration(k.r.IntN(15)) * time.Millisecond)
	}
}

// clone copies the folder as a whole, and goes on in one or the other.
func (k *worker) clone(ctx context.Context) {
	c := *k
	c.path, c.known, c.clones = fmt.Sprintf("w%d-clone%d", k.id, len(k.clones)), map[string][]*value{}, nil
	d, err := k.cl.Make(ctx, &meta.Make{Parent: k.w.bucket.Root, Name: c.path, Kind: meta.Dir, Mode: 0755})
	if err != nil {
		return // the name isn't used again: see below
	}
	c.dir = d.Ino
	for x, v := range k.known {
		c.known[x] = slices.Clone(v)
	}
	if err = k.cl.Do(ctx, "clone", &meta.Clone{From: k.dir, Ino: c.dir}, nil); err == nil {
		k.w.ack()
		k.w.cloned.Add(1)
		if k.r.IntN(2) == 0 {
			k.dir, c.dir, k.path, c.path = c.dir, k.dir, c.path, k.path
		}
	} else {
		c.known = map[string][]*value{}
		if c := meta.CodeOf(err); c != meta.Unavailable && !errors.As(err, new(*client.Unknown)) {
			k.w.fail("cloning %s: %v", k.path, err)
		}
	}
	k.clones = append(k.clones, &c)
}

// race tries to make a name that all workers try to make. One may succeed.
func (k *worker) race(ctx context.Context, n int) {
	k.w.races.Add(1)
	round := int(time.Since(k.w.c.begun) / (300 * time.Millisecond))
	d, err := k.cl.Lookup(ctx, k.w.bucket.Root, "race")
	if err != nil {
		return
	}
	me := fmt.Sprintf("%d-%d", k.id, n)
	_, err = k.cl.Make(ctx, &meta.Make{Parent: d.Ino, Name: fmt.Sprint(round), Kind: meta.Symlink, Mode: 0777, Target: me})
	if err == nil {
		k.w.mu.Lock()
		k.w.race[round] = append(k.w.race[round], me)
		k.w.mu.Unlock()
		k.w.acked.Add(1)
	}
}

// read gets what is at a path now.
func (k *worker) read(ctx context.Context, name string) (*value, error) {
	for try := 0; ; try++ {
		i, err := k.other.Lookup(ctx, k.dir, name)
		if meta.CodeOf(err) == meta.NoEntry {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		v := &value{target: i.Target, mode: i.Mode, uid: i.UID, file: i.Kind == meta.File}
		if v.file && i.Size > 0 {
			v.data = make([]byte, i.Size)
			n, now, err := k.other.ReadAt(ctx, i.Ino, v.data, 0)
			if err != nil && err != io.EOF {
				return nil, err
			}
			if n != len(v.data) || now.Version != i.Version {
				if try < 5 {
					continue
				}
				return nil, fmt.Errorf("read %d of %d bytes", n, len(v.data))
			}
		}
		return v, nil
	}
}

func (k *worker) check(ctx context.Context, name string, final bool) {
	v, err := k.read(ctx, name)
	if err != nil {
		if final {
			k.w.fail("%s/%s can't be read: %v", k.path, name, err)
		} else {
			k.w.refused.Add(1)
		}
		return
	}
	k.w.reads.Add(1)
	for _, x := range k.known[name] {
		if v.equal(x) {
			return
		}
	}
	k.w.fail("%s/%s is %v, but was acknowledged as %v", k.path, name, v, k.known[name])
}

// verify checks everything at the end.
func (w *work) verify() {
	var wg sync.WaitGroup
	all := slices.Clone(w.who)
	for _, k := range w.who {
		all = append(all, k.clones...)
	}
	for _, k := range all {
		wg.Go(func() {
			for name := range k.known {
				k.check(context.Background(), name, true)
				w.checked.Add(1)
			}
		})
	}
	wg.Wait()
	cl := w.client("verify")
	d, err := cl.Lookup(context.Background(), w.bucket.Root, "race")
	if err != nil {
		w.fail("the race folder: %v", err)
		return
	}
	for round, who := range w.race {
		if len(who) > 1 {
			w.fail("%d clients were told they made race/%d", len(who), round)
		}
		i, err := cl.Lookup(context.Background(), d.Ino, fmt.Sprint(round))
		if err != nil || i.Target != who[0] {
			w.fail("race/%d: made by %s, is %v, %v", round, who[0], i, err)
		}
		w.checked.Add(1)
	}
}

func (w *work) count() map[string]int64 {
	return map[string]int64{"acknowledged": w.acked.Load(), "unknown": w.unknown.Load(), "refused": w.refused.Load(),
		"reads_checked": w.reads.Load(), "names_checked_at_end": w.checked.Load(), "races": w.races.Load(), "clones": w.cloned.Load(), "failures": w.bad.Load()}
}

// deleted checks that, once nothing changes any more, surplus and unused chunks
// do go and each chunk in use has exactly its copies.
func (c *cluster) deleted(w *work, fail func(string, ...any)) {
	var s *meta.Status
	var on []string
	for end := time.Now().Add(80 * time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		ok, x := c.repaired(20 * time.Second)
		if x == nil {
			continue
		}
		s = x
		var stored uint64
		on = nil
		for _, v := range s.Servers {
			for _, d := range v.DiskStats {
				stored += d.Chunks
				on = append(on, fmt.Sprintf("%s: %d", v.ID, d.Chunks))
			}
		}
		if ok && s.Repair.Unused == 0 && s.Repair.Over == 0 && stored == uint64(*copies)*s.Repair.Scanned && s.Repair.Waiting == 0 {
			c.say("%d chunks, each stored exactly %d times; %d copies made, %d removed by this master", s.Repair.Scanned, *copies, s.Repair.CopiesMade, s.Repair.CopiesCut)
			w.verify()
			return
		}
	}
	if s == nil {
		fail("no status at the end")
		return
	}
	fail("chunks that should be gone are still there: %+v, stored %v", s.Repair, on)
}
