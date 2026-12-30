// Package wire is how the parts talk: over TLS 1.3, where both sides prove they
// hold the cluster key: most requests by frames (mux.go), long ones by HTTP. Requests and answers are msgpack, chunks are bytes.
package wire

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/version"
)

// ClusterKey is the secret all parts of one cluster share.
type ClusterKey [32]byte

func NewClusterKey() (k ClusterKey) { rand.Read(k[:]); return k }

func (k ClusterKey) String() string { return base64.StdEncoding.EncodeToString(k[:]) }

func ParseClusterKey(s string) (k ClusterKey, err error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != len(k) {
		return k, errors.New("the cluster key must be 32 bytes in base64: make one with \"sennit key\"")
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

// TLS returns the settings for both sides. Each side accepts only the one key
// made from the cluster key, so neither names nor authorities matter. The
// certificate also has the version, and each side refuses one it doesn't work
// with.
func (k ClusterKey) TLS() (server, client *tls.Config, err error) { return k.tls(version.Version) }

func (k ClusterKey) tls(ver string) (server, client *tls.Config, err error) {
	priv := ed25519.NewKeyFromSeed(k.Derive("tls"))
	pub := priv.Public().(ed25519.PublicKey)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: serverName, SerialNumber: ver}, DNSNames: []string{serverName},
		NotBefore: time.Unix(0, 0), NotAfter: time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, nil, err
	}
	base := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{protoHTTP},
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			if p, ok := cs.PeerCertificates[0].PublicKey.(ed25519.PublicKey); !ok || !p.Equal(pub) {
				return errors.New("the other side has another cluster key")
			}
			if v := cs.PeerCertificates[0].Subject.SerialNumber; !version.Works(v) {
				return version.Refusal(v)
			}
			return nil
		}}
	server = base.Clone()
	server.ClientAuth = tls.RequireAnyClientCert
	server.NextProtos = []string{protoMux, protoHTTP}
	client = base.Clone()
	client.ServerName = serverName
	client.InsecureSkipVerify = true // VerifyConnection checks the key itself
	client.ClientSessionCache = tls.NewLRUClientSessionCache(256)
	return server, client, nil
}

// Caller makes requests.
type Caller struct {
	http    *http.Client
	pool    *pool // for what fits in memory
	headers map[string]string
}

func NewCaller(tlsConf *tls.Config) *Caller {
	d := &net.Dialer{Timeout: 2 * time.Second, KeepAlive: 10 * time.Second}
	conf := tlsConf.Clone()
	conf.NextProtos = []string{protoMux}
	td := &tls.Dialer{NetDialer: d, Config: conf}
	p := &pool{idle: 5 * time.Minute, m: map[string]*links{}, dial: func(ctx context.Context, addr string) (net.Conn, error) {
		return td.DialContext(ctx, "tcp", addr)
	}}
	return &Caller{pool: p, http: &http.Client{Transport: &http.Transport{DialContext: d.DialContext, TLSClientConfig: tlsConf,
		TLSHandshakeTimeout: 3 * time.Second, MaxIdleConns: 512, MaxIdleConnsPerHost: 64, IdleConnTimeout: 60 * time.Second,
		DisableCompression: true, ReadBufferSize: 64 << 10, WriteBufferSize: 64 << 10}}}
}

// Idle sets how long a connection is kept without use, if d is more than 0. It
// is to be called before the first request.
func (c *Caller) Idle(d time.Duration) *Caller {
	if d > 0 {
		c.pool.idle = d
	}
	return c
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
	c.http.CloseIdleConnections()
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
	r, err := c.http.Do(req)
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

// Serve serves mux to holders of the cluster key until l is closed.
func Serve(l net.Listener, mux http.Handler, conf *tls.Config, log *slog.Logger) *http.Server {
	s := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){protoMux: serveMux},
		ErrorLog:     slog.NewLogLogger(quiet{log.Handler()}, slog.LevelDebug)}
	go s.Serve(tls.NewListener(l, conf))
	return s
}

type quiet struct{ slog.Handler }
