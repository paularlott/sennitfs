// Package wire is how the parts talk: over TLS 1.3, where both sides prove who
// they are (identity.go), and each request is allowed or not by that (access.go).
// Most requests go by frames (mux.go), long ones by HTTP. Requests and answers are
// msgpack, chunks are bytes.
package wire

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// ClusterKey is the secret that all others of a cluster come from. Only masters
// need it.
type ClusterKey [32]byte

func NewClusterKey() (k ClusterKey) { rand.Read(k[:]); return k }

func (k ClusterKey) String() string { return base64.StdEncoding.EncodeToString(k[:]) }

func ParseClusterKey(s string) (k ClusterKey, err error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != len(k) {
		return k, errors.New("the cluster key must be 32 bytes in base64: make one with \"sennit key cluster\"")
	}
	return ClusterKey(b), nil
}

// Derive makes a key for one purpose, which reveals neither the cluster key nor
// one for another purpose.
func (k ClusterKey) Derive(purpose string) []byte {
	b, err := hkdf.Key(sha256.New, k[:], nil, "sennit 1 "+purpose, 32)
	if err != nil {
		panic(err)
	}
	return b
}

const serverName = "sennit"

// Caller makes requests.
type Caller struct {
	http    *clients
	pool    *pool // for what fits in memory
	headers map[string]string
}

// sessions is the session cache of a part's client settings, and tells a Caller
// whose they are. When the part shows other certificates than before, sessions and
// connections from then are no longer used, as they stand for the old ones: once
// the other side has dropped the old cluster key it refuses them.
type sessions struct {
	key *PartKey
	mu  sync.Mutex
	of  int64 // changes of the key's trust
	now tls.ClientSessionCache
}

func (s *sessions) current() tls.ClientSessionCache {
	of := s.key.changes.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.now == nil || s.of != of {
		s.of, s.now = of, tls.NewLRUClientSessionCache(256)
	}
	return s.now
}

func (s *sessions) Get(k string) (*tls.ClientSessionState, bool) { return s.current().Get(k) }
func (s *sessions) Put(k string, x *tls.ClientSessionState)      { s.current().Put(k, x) }

// clients are for requests whose bodies don't fit in memory.
type clients struct {
	conf    *tls.Config
	dial    func(ctx context.Context, addr string) (net.Conn, error)
	routes  *Routes
	changes func() int64
	mu      sync.Mutex
	of      [2]int64                 // the changes of the key and of the routes
	m       map[service]*http.Client // by who has to answer
}

// to returns the client for what one of these answers.
func (c *clients) to(by service) *http.Client {
	of := [2]int64{c.changes(), c.routes.changed()}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || c.of != of {
		c.close() // those in use close when they have been idle for a while
		c.of, c.m = of, map[service]*http.Client{masters: c.make(masters), chunkServers: c.make(chunkServers)}
	}
	return c.m[by]
}

func (c *clients) close() {
	for _, h := range c.m {
		h.CloseIdleConnections()
	}
}

func (c *clients) make(by service) *http.Client {
	conf := fresh(c.conf)
	// A request is sent as soon as there is a connection, so who is there has to be
	// known before.
	conf.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := c.conf.VerifyConnection(cs); err != nil {
			return err
		}
		if i := identity(cs.PeerCertificates[1]); !i.Cluster && (by != chunkServers || !i.Is(RoleChunks)) {
			return imposter(i)
		}
		return nil
	}
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		conn, _, err := c.routes.connect(ctx, addr, c.dial)
		return conn, err
	}, TLSClientConfig: conf,
		TLSHandshakeTimeout: 3 * time.Second, MaxIdleConns: 512, MaxIdleConnsPerHost: 64, IdleConnTimeout: 60 * time.Second,
		DisableCompression: true, ReadBufferSize: 64 << 10, WriteBufferSize: 64 << 10}}
}

// fresh returns the settings with the session cache of now, for as long as the
// part shows what it does now.
func fresh(conf *tls.Config) *tls.Config {
	conf = conf.Clone()
	if s, ok := conf.ClientSessionCache.(*sessions); ok {
		conf.ClientSessionCache = s.current()
	}
	return conf
}

// NewCaller takes the client's settings of PartKey.TLS.
func NewCaller(tlsConf *tls.Config) *Caller {
	d := &net.Dialer{Timeout: 2 * time.Second, KeepAlive: 10 * time.Second}
	changes := func() int64 { return 0 }
	if s, ok := tlsConf.ClientSessionCache.(*sessions); ok {
		changes = s.key.changes.Load
	}
	conf := tlsConf.Clone()
	conf.NextProtos = []string{protoMux}
	p := &pool{idle: 5 * time.Minute, m: map[string]*links{}, changes: changes, dial: func(ctx context.Context, addr string) (net.Conn, error) {
		return (&tls.Dialer{NetDialer: d, Config: fresh(conf)}).DialContext(ctx, "tcp", addr)
	}}
	return &Caller{pool: p, http: &clients{conf: tlsConf, changes: changes, dial: func(ctx context.Context, addr string) (net.Conn, error) {
		return d.DialContext(ctx, "tcp", addr)
	}}}
}

func imposter(i *Identity) error {
	return fmt.Errorf("%s answers, and may not answer that", i)
}

// Idle sets how long a connection is kept without use, if d is more than 0. It
// is to be called before the first request.
func (c *Caller) Idle(d time.Duration) *Caller {
	if d > 0 {
		c.pool.idle = d
	}
	return c
}

// Over has connections use these routes. It is to be called before the first
// request.
func (c *Caller) Over(r *Routes) *Caller {
	c.pool.routes, c.http.routes = r, r
	return c
}

// like returns a caller with the headers of another, but its own connections.
func (c *Caller) like(o *Caller) *Caller {
	return &Caller{http: c.http, pool: c.pool, headers: o.headers}
}

// With returns a caller that sends a header with every request.
func (c *Caller) With(name, value string) *Caller {
	h := map[string]string{name: value}
	for k, v := range c.headers {
		h[k] = v
	}
	return &Caller{http: c.http, pool: c.pool, headers: h}
}

func (c *Caller) Close() {
	c.http.mu.Lock()
	c.http.close()
	c.http.mu.Unlock()
	c.pool.close()
}

const statusError = 460 // the body is a meta.Error

// Do sends a request with a body of bytes and returns the open answer.
func (c *Caller) Do(ctx context.Context, method, addr, path string, body []byte) (*http.Response, error) {
	return c.Send(ctx, method, addr, path, bytes.NewReader(body), int64(len(body)))
}

// Send is Do for a body that is read as it is sent.
func (c *Caller) Send(ctx context.Context, method, addr, path string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "https://"+addr+path, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	by := masters // or who may answer anything
	if r, ok := ruleOf(method, req.URL.Path); ok && r.by == chunkServers {
		by = chunkServers
	}
	r, err := c.http.to(by).Do(req)
	if err != nil {
		return nil, err
	}
	if r.StatusCode == http.StatusOK {
		return r, nil
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	return nil, failure(addr+path, r.StatusCode, b)
}

func failure(what string, status int, b []byte) error {
	if status == statusError {
		e := &meta.Error{}
		if err := meta.Decode(b, e); err != nil {
			return err
		}
		return e
	}
	return fmt.Errorf("%s: %s: %s", what, http.StatusText(status), strings.TrimSpace(string(b)))
}

// maxReply bounds an answer in memory.
const maxReply = 64 << 20

// Bytes sends a request and returns the answer's body. It shares connections
// with others: see mux.go.
func (c *Caller) Bytes(ctx context.Context, method, addr, path string, body []byte) ([]byte, error) {
	status, b, err := c.pool.ask(ctx, method, addr, path, c.headers[headerOf(path)], body)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, answered{failure(addr+path, status, b)}
	}
	return b, nil
}

// answered is an error that the other side answered with.
type answered struct{ error }

func (a answered) Unwrap() error { return a.error }

// Answered says whether an error came from the other side, so that the way there
// works.
func Answered(err error) bool { return errors.As(err, new(answered)) }

// Call sends in and decodes the answer into out, which may be nil.
func (c *Caller) Call(ctx context.Context, addr, path string, in, out any) error {
	b, err := c.Bytes(ctx, http.MethodPost, addr, path, meta.Encode(in))
	if err != nil || out == nil {
		return err
	}
	return meta.Decode(b, out)
}

// ReadBody reads a request's body, of at most max bytes.
func ReadBody(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	if r.ContentLength > max {
		return nil, &meta.Error{Code: meta.TooBig, Text: "request"}
	}
	if b, ok := r.Body.(*whole); ok {
		return b.b, nil
	}
	if r.ContentLength >= 0 {
		b := make([]byte, r.ContentLength)
		_, err := io.ReadFull(r.Body, b)
		return b, err
	}
	return io.ReadAll(http.MaxBytesReader(w, r.Body, max))
}

// Fail answers with an error, keeping its code if it has one.
func Fail(w http.ResponseWriter, err error) {
	var e *meta.Error
	if errors.As(err, &e) {
		w.WriteHeader(statusError)
		w.Write(meta.Encode(e))
		return
	}
	// Not http.Error: what it writes is in a buffer that is used again, and the
	// answer over a shared connection keeps what is written first as it is.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	w.Write([]byte(err.Error() + "\n"))
}

func Answer(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.Write(b)
}

// Handle serves a request made with Call.
func Handle[In any](mux *http.ServeMux, path string, fn func(ctx context.Context, in *In) (any, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		b, err := ReadBody(w, r, maxReply)
		if err != nil {
			Fail(w, err)
			return
		}
		in := new(In)
		if err := meta.Decode(b, in); err != nil {
			Fail(w, &meta.Error{Code: meta.Invalid, Text: err.Error()})
			return
		}
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		out, err := fn(context.WithValue(r.Context(), hostKey{}, host), in)
		if err != nil {
			Fail(w, err)
			return
		}
		Answer(w, meta.Encode(out))
	})
}

type hostKey struct{}

// Host is the address, without a port, that a request to a function given to
// Handle came from.
func Host(ctx context.Context) string {
	h, _ := ctx.Value(hostKey{}).(string)
	return h
}

// Serve serves mux until l is closed, to those that the rules and the door let in.
func Serve(l net.Listener, mux http.Handler, conf *tls.Config, door *Door, log *slog.Logger) *http.Server {
	s := &http.Server{Handler: guard(mux, door), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){protoMux: serveMux},
		ErrorLog:     slog.NewLogLogger(quiet{log.Handler()}, slog.LevelDebug)}
	go s.Serve(tls.NewListener(l, conf))
	return s
}

type quiet struct{ slog.Handler }
