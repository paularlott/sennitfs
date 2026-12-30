package master

import (
	"bytes"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
)

const (
	carryFor    = 5 * time.Second // then what is still used goes to chunk servers
	carryAtOnce = 16              // chunks stored at once
)

// carry says whether the content that comes with a change can go in the log: see
// package meta. How much of it there may be is a limit on what each master has to
// keep, and so needn't be exact.
func (m *Master) carry(c *meta.Command) error {
	c.CarryOn = 0
	if len(c.Carry) == 0 {
		return nil
	}
	n := 0
	for _, d := range c.Carry {
		n += len(d)
	}
	var have uint64
	if err := m.state.View(func(v *meta.View) error { have = v.Info().Carried; return nil }); err != nil {
		return err
	}
	if c.Op != "patch" || n > meta.MaxCarry || int64(have)+int64(n) > m.cfg.Carry {
		e := &meta.Error{Code: meta.NeedChunks, Text: "the masters don't take this"}
		for _, d := range c.Carry {
			e.Chunks = append(e.Chunks, chunkstore.Sum(d))
		}
		return e
	}
	c.CarryOn = m.node.Hosts()
	return nil
}

// putDown has chunk servers store what the masters have had for a while.
func (t *term) putDown() {
	for sleep(t.ctx, time.Second) {
		for t.putDownSome() && t.ctx.Err() == nil {
		}
	}
}

// putDownSome says whether there may be more.
func (t *term) putDownSome() bool {
	const some = 256
	type work struct {
		h    meta.Hash
		c    *meta.Chunk
		need needs
		now  int // machines that a write waits for
		data []byte
	}
	var l []work
	if err := t.view(func(v *meta.View) error {
		for _, h := range v.OldCarried(max(time.Now().UnixNano(), v.Info().Now)-int64(carryFor), some) {
			if c, ok := v.Chunk(h); ok && c.Used() {
				l = append(l, work{h, c, needsOf(v, c), v.NeedNow(c), v.Content(h)})
			}
		}
		return nil
	}); err != nil || len(l) == 0 {
		return false
	}
	p, err := t.places()
	if err != nil {
		return false
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, carryAtOnce)
	add, drop := &meta.AddCopies{}, &meta.DropCarried{}
	for _, w := range l {
		// Copies in its record may be on servers that are gone. Those don't count
		// in lacks, but would in the state.
		_, to := t.lacks(p, w.c, w.need)
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			there := p.good(w.c)
			machines := map[string]bool{}
			for _, x := range there {
				machines[x.s.Machine] = true
			}
			for _, d := range to {
				r := p.pull(t.epoch, w.h, nil, d.s)
				r.Soon, r.Disk, r.Data = true, d.disk, w.data
				var cp meta.Copy
				if err := t.call(d.s.Addr, "/chunks/pull", 20*time.Second, r, &cp); err != nil {
					t.log.Warn("storing a chunk that the masters have", "chunk", w.h, "to", d.s.ID, "error", err)
					continue
				}
				machines[d.s.Machine] = true
				mu.Lock()
				add.Copies = append(add.Copies, meta.Receipt{Hash: w.h, Copy: cp})
				mu.Unlock()
			}
			if len(machines) >= w.now {
				mu.Lock()
				drop.Hashes = append(drop.Hashes, w.h)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(add.Copies) > 0 {
		if err := t.own(t.ctx, "copies-add", add, nil); err != nil {
			t.log.Warn("recording copies", "copies", len(add.Copies), "error", err)
			return false
		}
	}
	if len(drop.Hashes) == 0 {
		return false
	}
	slices.SortFunc(drop.Hashes, func(a, b meta.Hash) int { return bytes.Compare(a[:], b[:]) })
	n := 0
	return t.own(t.ctx, "carried-drop", drop, &n) == nil && n > 0 && len(l) == some
}
