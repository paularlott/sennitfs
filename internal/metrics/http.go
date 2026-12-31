package metrics

import (
	"cmp"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// HTTP counts the requests to one server.
type HTTP struct {
	Name string

	now       atomic.Int64
	in, out   atomic.Uint64
	mu        sync.Mutex
	n         map[kind]uint64
	buckets   [len(bounds) + 1]uint64
	took      float64
	histogram uint64
}

type kind struct{ method, code string }

// bounds are those of the histogram, in seconds.
var bounds = [...]float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}

// Wrap counts what goes to h.
func (s *HTTP) Wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.now.Add(1)
		x := &counted{ResponseWriter: w, s: s}
		began, method := time.Now(), r.Method
		if r.Body != nil {
			r.Body = &body{r.Body, s}
		}
		defer func() {
			s.now.Add(-1)
			s.done(method, x.code, time.Since(began).Seconds())
		}()
		h.ServeHTTP(x, r)
	})
}

func (s *HTTP) done(method string, code int, took float64) {
	// A client can send any method, and must not make a new series by that.
	if !slices.Contains([]string{"GET", "HEAD", "PUT", "POST", "DELETE", "PATCH", "OPTIONS"}, method) {
		method = "other"
	}
	if code == 0 {
		code = http.StatusOK
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n == nil {
		s.n = map[kind]uint64{}
	}
	s.n[kind{method, strconv.Itoa(code/100) + "xx"}]++
	i, _ := slices.BinarySearch(bounds[:], took)
	s.buckets[i]++
	s.took += took
	s.histogram++
}

// counted passes all on. What else the writer below can do is found by
// http.ResponseController, through Unwrap.
type counted struct {
	http.ResponseWriter
	s    *HTTP
	code int
}

func (c *counted) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *counted) WriteHeader(code int) {
	if c.code == 0 && code >= 200 {
		c.code = code
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *counted) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.s.out.Add(uint64(n))
	return n, err
}

type body struct {
	io.ReadCloser
	s *HTTP
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.s.in.Add(uint64(n))
	return n, err
}

// Servers writes what was counted of some servers.
func Servers(w *Writer, l []*HTTP) {
	if len(l) == 0 {
		return
	}
	w.Counter("sennit_http_requests_total", "Requests answered, by server, method and class of the answer.")
	for _, s := range l {
		s.mu.Lock()
		var kinds []kind
		for k := range s.n {
			kinds = append(kinds, k)
		}
		slices.SortFunc(kinds, func(a, b kind) int { return cmp.Or(cmp.Compare(a.method, b.method), cmp.Compare(a.code, b.code)) })
		for _, k := range kinds {
			w.Add(float64(s.n[k]), "server", s.Name, "method", k.method, "code", k.code)
		}
		s.mu.Unlock()
	}
	w.Histogram("sennit_http_request_seconds", "How long requests took, until all of the answer was sent.")
	for _, s := range l {
		s.mu.Lock()
		sum := uint64(0)
		for i, le := range bounds {
			sum += s.buckets[i]
			w.add("_bucket", float64(sum), []string{"server", s.Name, "le", strconv.FormatFloat(le, 'g', -1, 64)})
		}
		w.add("_bucket", float64(s.histogram), []string{"server", s.Name, "le", "+Inf"})
		w.add("_sum", s.took, []string{"server", s.Name})
		w.add("_count", float64(s.histogram), []string{"server", s.Name})
		s.mu.Unlock()
	}
	w.Gauge("sennit_http_requests_in_flight", "Requests being answered.")
	for _, s := range l {
		w.Add(float64(s.now.Load()), "server", s.Name)
	}
	w.Counter("sennit_http_received_bytes_total", "Content that clients sent.")
	for _, s := range l {
		w.Add(float64(s.in.Load()), "server", s.Name)
	}
	w.Counter("sennit_http_sent_bytes_total", "Content sent to clients.")
	for _, s := range l {
		w.Add(float64(s.out.Load()), "server", s.Name)
	}
}
