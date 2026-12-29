package s3

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/clienttest"
	"github.com/paularlott/sennit/internal/meta"
)

// A SigV4 signer of its own, so that a mistake in the server's isn't made twice.

type creds struct{ key, secret, region string }

func mac(k []byte, s string) []byte {
	h := hmac.New(sha256.New, k)
	io.WriteString(h, s)
	return h.Sum(nil)
}

func hexsum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (c creds) derive(day string) []byte {
	return mac(mac(mac(mac([]byte("AWS4"+c.secret), day), c.region), "s3"), "aws4_request")
}

func esc(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

func canonQuery(q url.Values) string {
	var l []string
	for k, vs := range q {
		for _, v := range vs {
			l = append(l, esc(k)+"="+esc(v))
		}
	}
	sort.Strings(l)
	return strings.Join(l, "&")
}

func escPath(p string) string { return strings.ReplaceAll(esc(p), "%2F", "/") }

// sign signs a request made with url path escPath and returns the signature.
func (c creds) sign(r *http.Request, payload string, at time.Time) string {
	stamp := at.UTC().Format("20060102T150405Z")
	r.Header.Set("X-Amz-Date", stamp)
	r.Header.Set("X-Amz-Content-Sha256", payload)
	names := []string{"host"}
	for k := range r.Header {
		if l := strings.ToLower(k); l != "authorization" {
			names = append(names, l)
		}
	}
	sort.Strings(names)
	var hs string
	for _, n := range names {
		v := r.Host
		if n != "host" {
			v = strings.TrimSpace(strings.Join(r.Header.Values(n), ","))
		}
		hs += n + ":" + v + "\n"
	}
	sig := c.finish(r.Method+"\n"+escPath(r.URL.Path)+"\n"+canonQuery(r.URL.Query())+"\n"+hs+"\n"+strings.Join(names, ";")+"\n"+payload, stamp)
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", c.key, c.scope(stamp), strings.Join(names, ";"), sig))
	return sig
}

func (c creds) scope(stamp string) string { return stamp[:8] + "/" + c.region + "/s3/aws4_request" }

func (c creds) finish(canonical, stamp string) string {
	return hex.EncodeToString(mac(c.derive(stamp[:8]), "AWS4-HMAC-SHA256\n"+stamp+"\n"+c.scope(stamp)+"\n"+hexsum([]byte(canonical))))
}

func (c creds) presign(method, host, path string, q url.Values, signedHeaders http.Header, at time.Time, seconds int) string {
	stamp := at.UTC().Format("20060102T150405Z")
	if q == nil {
		q = url.Values{}
	}
	names, hs := []string{"host"}, map[string]string{"host": host}
	for k := range signedHeaders {
		names = append(names, strings.ToLower(k))
		hs[strings.ToLower(k)] = signedHeaders.Get(k)
	}
	sort.Strings(names)
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", c.key+"/"+c.scope(stamp))
	q.Set("X-Amz-Date", stamp)
	q.Set("X-Amz-Expires", fmt.Sprint(seconds))
	q.Set("X-Amz-SignedHeaders", strings.Join(names, ";"))
	lines := ""
	for _, n := range names {
		lines += n + ":" + hs[n] + "\n"
	}
	sig := c.finish(method+"\n"+escPath(path)+"\n"+canonQuery(q)+"\n"+lines+"\n"+strings.Join(names, ";")+"\nUNSIGNED-PAYLOAD", stamp)
	return "http://" + host + escPath(path) + "?" + canonQuery(q) + "&X-Amz-Signature=" + sig
}

// chunked encodes a body as aws-chunked. With seed "" its chunks aren't signed.
// trailer is "name:value" or "".
func (c creds) chunked(data []byte, size int, seed, trailer string, at time.Time) []byte {
	stamp := at.UTC().Format("20060102T150405Z")
	k := c.derive(stamp[:8])
	var out bytes.Buffer
	prev := seed
	for {
		n := min(size, len(data))
		if seed == "" {
			fmt.Fprintf(&out, "%x\r\n", n)
		} else {
			prev = hex.EncodeToString(mac(k, "AWS4-HMAC-SHA256-PAYLOAD\n"+stamp+"\n"+c.scope(stamp)+"\n"+prev+"\n"+hexsum(nil)+"\n"+hexsum(data[:n])))
			fmt.Fprintf(&out, "%x;chunk-signature=%s\r\n", n, prev)
		}
		if n == 0 {
			break
		}
		out.Write(data[:n])
		out.WriteString("\r\n")
		data = data[n:]
	}
	if trailer != "" {
		out.WriteString(trailer + "\r\n")
		if seed != "" {
			fmt.Fprintf(&out, "x-amz-trailer-signature:%s\r\n",
				hex.EncodeToString(mac(k, "AWS4-HMAC-SHA256-TRAILER\n"+stamp+"\n"+c.scope(stamp)+"\n"+prev+"\n"+hexsum([]byte(trailer+"\n")))))
		}
	}
	out.WriteString("\r\n")
	return out.Bytes()
}

// ---- a server to test

const cs = 64 << 10

type rig struct {
	t       *testing.T
	cluster *clienttest.Cluster
	c       *client.Client
	s       *server
	http    *httptest.Server
	hook    atomic.Pointer[func(string) error]
}

// fail sets what the cluster asks before and after each request. Requests may
// be under way, so the cluster's own field isn't touched again.
func (g *rig) fail(fn func(what string) error) { g.hook.Store(&fn) }

type user struct {
	*rig
	creds
}

func newRig(t *testing.T, chunk uint32) *rig {
	t.Helper()
	cl, err := clienttest.New(t.TempDir(), 3, chunk)
	if err != nil {
		t.Fatal(err)
	}
	// With as much patience as a real one has.
	g := &rig{t: t, cluster: cl, c: client.New(client.Config{Cluster: cl, Gateway: "s3-1", Kind: "s3"})}
	g.fail(nil)
	cl.Fail = func(what string) error {
		if fn := *g.hook.Load(); fn != nil {
			return fn(what)
		}
		return nil
	}
	log := slog.New(slog.DiscardHandler)
	if testing.Verbose() && os.Getenv("S3_LOG") != "" {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	g.s = New(g.c, Options{Logger: log}).(*server)
	g.http = httptest.NewServer(g.s)
	t.Cleanup(func() {
		g.http.Close()
		g.fail(nil)
		g.c.Close()
		for _, p := range cl.Check() {
			t.Error("state:", p)
		}
		cl.Close()
	})
	return g
}

func (g *rig) user(u meta.User) *user {
	g.t.Helper()
	u.Key = "KEY" + strings.ToUpper(u.Name)
	n, err := g.c.PutUser(g.t.Context(), u, "secret of "+u.Name)
	if err != nil {
		g.t.Fatal(err)
	}
	return &user{g, creds{n.User.Key, n.Secret, "us-east-1"}}
}

// setup gives an admin and a bucket "bkt".
func setup(t *testing.T) (*rig, *user) {
	g := newRig(t, cs)
	a := g.user(meta.User{Name: "root", Admin: true, UID: 1000, GID: 1001})
	a.want(200, "PUT", "/bkt", nil, nil)
	return g, a
}

type answer struct {
	status int
	h      http.Header
	body   []byte
	err    error // while reading the body
}

func (a answer) code() string {
	_, s, _ := strings.Cut(string(a.body), "<Code>")
	s, _, _ = strings.Cut(s, "</Code>")
	return s
}

// request makes a request of path?query, as yet unsigned. Headers are "Name: value".
func (g *rig) request(method, target string, headers []string, body []byte) *http.Request {
	path, query := target, ""
	if n := strings.LastIndex(target, "?"); n >= 0 {
		path, query = target[:n], target[n+1:]
	}
	r, err := http.NewRequest(method, g.http.URL+escPath(path), bytes.NewReader(body))
	if err != nil {
		panic(err)
	}
	r.URL.RawQuery = query
	for _, h := range headers {
		k, v, _ := strings.Cut(h, ": ")
		r.Header.Add(k, v)
	}
	return r
}

func send(r *http.Request) answer {
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return answer{err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, resp.Header, b, err}
}

func (u *user) do(method, target string, headers []string, body []byte) answer {
	r := u.request(method, target, headers, body)
	u.sign(r, hexsum(body), time.Now())
	return send(r)
}

func (u *user) want(status int, method, target string, headers []string, body []byte) answer {
	u.t.Helper()
	a := u.do(method, target, headers, body)
	if a.err != nil || a.status != status {
		u.t.Fatalf("%s %s: %d %s %v, want %d", method, target, a.status, a.body, a.err, status)
	}
	return a
}

func (u *user) fails(status int, code, method, target string, headers []string, body []byte) {
	u.t.Helper()
	if a := u.want(status, method, target, headers, body); a.code() != code {
		u.t.Fatalf("%s %s: %s, want %s", method, target, a.body, code)
	}
}

func (u *user) has(target string, want []byte) answer {
	u.t.Helper()
	a := u.want(200, "GET", target, nil, nil)
	if !bytes.Equal(a.body, want) {
		u.t.Fatalf("%s: got %d bytes, other than the %d wanted", target, len(a.body), len(want))
	}
	return a
}

func random(n int) []byte { b := make([]byte, n); rand.Read(b); return b }
