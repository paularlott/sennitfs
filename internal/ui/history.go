package ui

import (
	"context"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// history is what the graphs show. This server collects it itself by asking for
// the cluster's status, so it outlives a change of the active master and is gone
// when this server is restarted.
type history struct {
	mu     sync.Mutex
	fine   []sample // each one taken, for an hour
	coarse []sample // one for each minute, for a day
	minute []sample // of the minute now
	last   map[string]counted
	rates  map[string][6]float64 // of each chunk server, now
}

const (
	fineFor   = time.Hour
	coarseFor = 24 * time.Hour
)

// sample is one moment. What isn't known is NaN.
type sample struct {
	at                    time.Time
	health                int // see below
	read, written, copied float64
	reads, writes         float64 // of clients, a second
	queries, changes      float64
	used, under           float64
}

const (
	good = iota
	warn
	wrong
	silent // the cluster didn't answer
)

// counted are counters of a process, and its own time when they were read.
type counted struct {
	instance string
	uptime   int64
	n        [6]uint64
}

var unknown = math.NaN()

// rate is how much was added a second since the last time. Its own clock is
// used, as what it said may be some seconds old. Something seen for the first
// time has none, but a process that was restarted began at zero.
func (h *history) rate(id string, now counted) (r [6]float64, ok bool) {
	was, seen := h.last[id]
	h.last[id] = now
	if !seen {
		return r, false
	}
	if was.instance != now.instance {
		was = counted{}
	}
	d := now.uptime - was.uptime
	if d <= 0 {
		return h.rates[id], true // nothing new was said
	}
	for i := range r {
		if now.n[i] >= was.n[i] {
			r[i] = float64(now.n[i]-was.n[i]) / (float64(d) / 1e9)
		}
	}
	h.rates[id] = r
	return r, true
}

// add takes a sample of st, or of the cluster not answering if that is nil.
func (h *history) add(at time.Time, st *meta.Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.last == nil {
		h.last, h.rates = map[string]counted{}, map[string][6]float64{}
	}
	s := sample{at, silent, unknown, unknown, unknown, unknown, unknown, unknown, unknown, unknown, unknown}
	if st == nil {
		clear(h.rates)
	} else {
		s.health = good
		for _, a := range summarise(st).Alerts {
			if a.Level == "bad" {
				s.health = wrong
				break
			}
			s.health = warn
		}
		s.used, s.under = 0, float64(st.Repair.Under)
		var sum [6]float64
		known := false
		for _, v := range st.Servers {
			for _, d := range v.DiskStats {
				s.used += float64(d.Used)
			}
			if !v.Up {
				h.rates[v.ID] = [6]float64{}
				continue
			}
			r, ok := h.rate(v.ID, counted{v.Traffic.Instance, v.Traffic.Uptime, [6]uint64{v.Traffic.Read, v.Traffic.Written, v.Traffic.Copied, v.Traffic.Reads, v.Traffic.Writes, v.Traffic.Copies}})
			if ok {
				known = true
				for i := range sum {
					sum[i] += r[i]
				}
			}
		}
		if known {
			s.read, s.written, s.copied, s.reads, s.writes = sum[0], sum[1], sum[2], sum[3], sum[4]
		}
		if w := st.Work; w.Instance != "" {
			if r, ok := h.rate("\x00master", counted{w.Instance, w.Uptime, [6]uint64{w.Queries, w.Changes}}); ok {
				s.queries, s.changes = r[0], r[1]
			}
		}
	}
	h.fine = keep(append(h.fine, s), at.Add(-fineFor))
	if n := len(h.minute); n > 0 && !h.minute[n-1].at.Truncate(time.Minute).Equal(at.Truncate(time.Minute)) {
		h.coarse = keep(append(h.coarse, mean(h.minute)), at.Add(-coarseFor))
		h.minute = h.minute[:0]
	}
	h.minute = append(h.minute, s)
}

func keep(l []sample, since time.Time) []sample {
	n := 0
	for n < len(l) && l[n].at.Before(since) {
		n++
	}
	return append(l[:0], l[n:]...)
}

// mean makes one sample of several, which is as unwell as the worst of them.
func mean(l []sample) sample {
	m := l[len(l)-1]
	for _, s := range l {
		m.health = max(m.health, s.health)
	}
	of := func(get func(*sample) *float64) {
		sum, n := 0.0, 0
		for i := range l {
			if x := *get(&l[i]); !math.IsNaN(x) {
				sum += x
				n++
			}
		}
		*get(&m) = sum / float64(n) // NaN for none
	}
	for _, get := range []func(*sample) *float64{
		func(s *sample) *float64 { return &s.read }, func(s *sample) *float64 { return &s.written },
		func(s *sample) *float64 { return &s.copied }, func(s *sample) *float64 { return &s.queries },
		func(s *sample) *float64 { return &s.changes }, func(s *sample) *float64 { return &s.used },
		func(s *sample) *float64 { return &s.under }, func(s *sample) *float64 { return &s.reads },
		func(s *sample) *float64 { return &s.writes },
	} {
		of(get)
	}
	return m
}

// watch takes samples until ctx is done.
func (s *server) watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		c, cancel := context.WithTimeout(ctx, statusWait)
		st, err := s.c.Status(c)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			st = nil
		}
		s.past.add(time.Now(), st)
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

// fill adds the current rates to what is known of the chunk servers.
func (h *history) fill(o *overview) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range o.Servers {
		if r, ok := h.rates[o.Servers[i].ID]; ok {
			o.Servers[i].Read, o.Servers[i].Written, o.Servers[i].Copied = &r[0], &r[1], &r[2]
			o.Servers[i].Reads, o.Servers[i].Writes, o.Servers[i].Copies = &r[3], &r[4], &r[5]
		}
	}
}

// past is a list for each thing, all of the same length. Null is not known.
type past struct {
	Seconds int        `json:"seconds"` // how far back was asked for
	At      []int64    `json:"at"`      // Unix ms
	Health  []int      `json:"health"`  // 0 good, 1 a warning, 2 a problem, 3 no answer
	Read    []*float64 `json:"read"`    // bytes a second, as the others
	Written []*float64 `json:"written"`
	Copied  []*float64 `json:"copied"`
	Reads   []*float64 `json:"reads"` // by clients, a second
	Writes  []*float64 `json:"writes"`
	Queries []*float64 `json:"queries"` // requests a second
	Changes []*float64 `json:"changes"`
	Used    []*float64 `json:"used"` // bytes
	Under   []*float64 `json:"under"`
}

// points is how many a graph gets at most.
const points = 240

func (h *history) since(now time.Time, d time.Duration) *past {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.fine
	if d > fineFor {
		l = append(h.coarse[:len(h.coarse):len(h.coarse)], h.minute...)
	}
	for len(l) > 0 && l[0].at.Before(now.Add(-d)) {
		l = l[1:]
	}
	p := &past{Seconds: int(d / time.Second), At: []int64{}, Health: []int{}}
	add := func(to *[]*float64, x float64) {
		if math.IsNaN(x) {
			*to = append(*to, nil)
			return
		}
		*to = append(*to, &x)
	}
	// Samples are put together by the clock, so a point stays what it is while
	// new ones come.
	step := d / points
	for len(l) > 0 {
		n := 1
		for n < len(l) && l[n].at.Truncate(step).Equal(l[0].at.Truncate(step)) {
			n++
		}
		s := mean(l[:n])
		l = l[n:]
		p.At, p.Health = append(p.At, s.at.UnixMilli()), append(p.Health, s.health)
		add(&p.Read, s.read)
		add(&p.Written, s.written)
		add(&p.Copied, s.copied)
		add(&p.Reads, s.reads)
		add(&p.Writes, s.writes)
		add(&p.Queries, s.queries)
		add(&p.Changes, s.changes)
		add(&p.Used, s.used)
		add(&p.Under, s.under)
	}
	return p
}

func (s *server) history(w http.ResponseWriter, r *http.Request) error {
	d, ok := map[string]time.Duration{"15m": 15 * time.Minute, "1h": time.Hour, "24h": 24 * time.Hour}[r.URL.Query().Get("last")]
	if !ok {
		return bad("last has to be 15m, 1h or 24h.")
	}
	reply(w, http.StatusOK, s.past.since(time.Now(), d))
	return nil
}
