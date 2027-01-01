package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/clienttest"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/wire"
)

const password = "correct horse"

type rig struct {
	t       *testing.T
	cluster *clienttest.Cluster
	cl      *client.Client
	h       http.Handler
	cookie  *http.Cookie
	log     *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newRig(t *testing.T) *rig {
	t.Helper()
	c, err := clienttest.New(t.TempDir(), 4, 4096)
	if err != nil {
		t.Fatal(err)
	}
	cl := c.Client("ui")
	t.Cleanup(func() {
		for _, p := range c.Check() {
			t.Errorf("state: %s", p)
		}
		cl.Close()
		c.Close()
	})
	log := &syncBuffer{}
	h := New(cl, Options{Password: password, Logger: slog.New(slog.NewTextHandler(log, nil))})
	return &rig{t: t, cluster: c, cl: cl, h: h, log: log}
}

// send makes a request as the page does, with the cookie if logged in.
func (r *rig) send(method, target, body string, change ...func(*http.Request)) *httptest.ResponseRecorder {
	r.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set(Header, "1")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.cookie != nil {
		req.AddCookie(r.cookie)
	}
	for _, f := range change {
		f(req)
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return w
}

// ok sends a request that has to succeed and reads the answer into out.
func (r *rig) ok(method, target, body string, out any) {
	r.t.Helper()
	w := r.send(method, target, body)
	if w.Code/100 != 2 {
		r.t.Fatalf("%s %s: %d %s", method, target, w.Code, w.Body)
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			r.t.Fatalf("%s %s: %v: %s", method, target, err, w.Body)
		}
	}
}

func (r *rig) refused(status int, method, target, body string) string {
	r.t.Helper()
	w := r.send(method, target, body)
	var p problem
	json.Unmarshal(w.Body.Bytes(), &p)
	if w.Code != status {
		r.t.Errorf("%s %s %s: %d %s, want %d", method, target, body, w.Code, w.Body, status)
	}
	return p.Error
}

func (r *rig) login() *rig {
	r.t.Helper()
	w := r.send("POST", "/api/login", `{"name":"admin","password":"`+password+`"}`)
	if w.Code != 200 {
		r.t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	r.cookie = w.Result().Cookies()[0]
	return r
}

func (r *rig) put(bucket, path string, data []byte) {
	r.t.Helper()
	ctx := context.Background()
	b, err := r.cl.Bucket(ctx, bucket)
	if err != nil {
		r.t.Fatal(err)
	}
	x, err := r.cl.Build(ctx, b, bytes.NewReader(data), false)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.cl.Put(ctx, &meta.PutObject{Bucket: bucket, Path: path, ETag: x.ETag(), UID: 7, GID: 8}, x); err != nil {
		r.t.Fatal(err)
	}
}

// With no account in the configuration only users that the masters know get in.
func TestNoPassword(t *testing.T) {
	r := newRig(t)
	r.h = New(r.cl, Options{})
	var sess session
	if r.ok("GET", "/api/session", "", &sess); !sess.Empty || sess.Authenticated {
		t.Errorf("%+v", sess)
	}
	for _, body := range []string{`{}`, `{"name":"admin","password":""}`, `{"name":"admin","password":"admin"}`} {
		r.refused(401, "POST", "/api/login", body)
	}
	r.user(meta.User{Name: "ann", UI: meta.UIWrite}, "")
	time.Sleep(knownFor)
	if r.ok("GET", "/api/session", "", &sess); sess.Empty {
		t.Error("nobody can sign in, it says")
	}
	r.as("ann")
	r.ok("GET", "/api/users", "", nil)
}

// user makes a user whose password is "password of NAME".
func (r *rig) user(u meta.User, key string) *meta.User {
	r.t.Helper()
	u.Key = key
	secret := ""
	if key != "" {
		secret = "secret"
	}
	n, err := r.cl.PutAccount(r.t.Context(), u, secret, "password of "+u.Name, false)
	if err != nil {
		r.t.Fatal(err)
	}
	return &n.User
}

func (r *rig) as(name string) *rig {
	r.t.Helper()
	r.cookie = nil
	w := r.send("POST", "/api/login", `{"name":"`+name+`","password":"password of `+name+`"}`)
	if w.Code != 200 {
		r.t.Fatalf("login of %s: %d %s", name, w.Code, w.Body)
	}
	r.cookie = w.Result().Cookies()[0]
	return r
}

// Who may only look changes nothing, whatever is asked for, and sees files only of
// their buckets.
func TestReadOnly(t *testing.T) {
	r := newRig(t).login()
	for _, b := range []string{"mine", "other"} {
		r.ok("POST", "/api/buckets", `{"name":"`+b+`","copies":1}`, nil)
		r.put(b, "file", []byte("content of "+b))
	}
	admin := r.cookie
	u := r.user(meta.User{Name: "eve", UI: meta.UIRead, Grants: []meta.Grant{{Bucket: "mine", Write: true}}}, "EVE")
	r.as("eve")
	var sess session
	if r.ok("GET", "/api/session", "", &sess); !reflect.DeepEqual(sess, session{Authenticated: true, Name: "eve", Version: version.Version, APIVersions: apiVersions}) {
		t.Errorf("%+v", sess)
	}
	for _, c := range apiCalls {
		if c.method != "GET" || strings.HasPrefix(c.target, "/api/users") {
			target := strings.Replace(c.target, "abc", "mine", 1)
			if why := r.refused(403, c.method, target, `{}`); why != readOnly.text {
				t.Errorf("%s %s: %s", c.method, target, why)
			}
		}
	}
	r.ok("GET", "/api/overview", "", nil)
	var l []bucket
	if r.ok("GET", "/api/buckets", "", &l); len(l) != 2 || !l[0].Open || l[1].Open {
		t.Errorf("%+v", l)
	}
	r.ok("GET", "/api/buckets/mine/files", "", nil)
	if w := r.send("GET", "/api/buckets/mine/download?path=file", ""); w.Body.String() != "content of mine" {
		t.Error(w.Code, w.Body)
	}
	r.refused(403, "GET", "/api/buckets/other/files", "")
	r.refused(403, "GET", "/api/buckets/other/download?path=file", "")
	r.refused(403, "GET", "/api/buckets/other/snapshots", "")
	r.ok("GET", "/api/buckets/mine/snapshots", "", nil)

	// What changes counts for who is signed in already.
	eve := r.cookie
	change := func(body string) {
		t.Helper()
		r.cookie = admin
		r.ok("PATCH", "/api/users/EVE", body, nil)
		r.cookie = eve
	}
	// Where a bucket goes by owner and mode, those count too.
	posix := func(on string) {
		t.Helper()
		r.cookie = admin
		r.ok("PATCH", "/api/buckets/mine", `{"copies":1,"writeCopies":1,"posix":`+on+`}`, nil)
		r.cookie = eve
	}
	posix("true")
	if why := r.refused(403, "GET", "/api/buckets/mine/files", ""); !strings.Contains(why, "no user id") {
		t.Error(why)
	}
	change(`{"name":"eve","ui":"read","uid":1000,"gids":[1000,5],"grants":[{"bucket":"mine"}]}`)
	mode := func(path string, m uint32) {
		t.Helper()
		i, err := r.cl.Path(t.Context(), "mine", path)
		if err == nil {
			_, err = r.cl.SetAttr(t.Context(), &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Mode: &m}})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	r.ok("GET", "/api/buckets/mine/files", "", nil)
	r.ok("GET", "/api/buckets/mine/download?path=file", "", nil)
	mode("file", 0600)
	if why := r.refused(403, "GET", "/api/buckets/mine/download?path=file", ""); why != shut.text {
		t.Error(why)
	}
	change(`{"name":"eve","ui":"write","uid":1000,"gids":[1000,5]}`)
	r.cookie = admin
	r.refused(400, "PATCH", "/api/users/EVE", `{"name":"eve","uid":0,"gids":[5]}`)
	posix("false")

	change(`{"name":"eve","ui":"write"}`)
	r.ok("GET", "/api/buckets/other/files", "", nil)
	r.ok("POST", "/api/buckets", `{"name":"hers","copies":1}`, nil)
	change(`{"name":"eve","ui":"read"}`)
	r.refused(403, "POST", "/api/buckets", `{"name":"more","copies":1}`)
	change(`{"name":"eve","ui":"read","password":"another one"}`)
	r.refused(401, "GET", "/api/buckets", "")
	r.refused(401, "POST", "/api/login", `{"name":"eve","password":"password of eve"}`)
	w := r.send("POST", "/api/login", `{"name":"eve","password":"another one"}`)
	eve = w.Result().Cookies()[0]
	change(`{"name":"eve","ui":""}`)
	r.refused(401, "GET", "/api/buckets", "")
	r.refused(401, "POST", "/api/login", `{"name":"eve","password":"another one"}`)
	if r.cookie = admin; u.UI != meta.UIRead {
		t.Error(u.UI)
	}
	r.ok("DELETE", "/api/users/EVE", "", nil)
}

// While the cluster doesn't answer, who is signed in can go on looking.
func TestUsersWithoutCluster(t *testing.T) {
	r := newRig(t)
	r.user(meta.User{Name: "eve", UI: meta.UIWrite}, "EVE")
	r.as("eve")
	r.ok("GET", "/api/session", "", nil)
	r.cluster.Fail = func(what string) error {
		if what == "query:users" {
			return &meta.Error{Code: meta.Internal, Text: "away"}
		}
		return nil
	}
	time.Sleep(knownFor + 100*time.Millisecond)
	var sess session
	if r.ok("GET", "/api/session", "", &sess); !sess.Authenticated {
		t.Error("signed out")
	}
	time.Sleep(knownFor + 100*time.Millisecond)
	if w := r.send("DELETE", "/api/users/EVE", ""); w.Code < 500 {
		t.Error(w.Code, w.Body)
	}
}

func TestPasswordsAndTokens(t *testing.T) {
	r := newRig(t).login()
	var made struct{ Key, Secret, Password, Token string }
	r.ok("POST", "/api/users", `{"name":"ann","ui":"read","grants":[{"bucket":"mine","write":true}]}`, &made)
	if len(made.Password) != 20 {
		t.Errorf("made up: %q", made.Password)
	}
	admin, password := r.cookie, made.Password
	r.cookie = nil
	r.ok("POST", "/api/login", `{"name":"ann","password":"`+password+`"}`, nil)
	r.cookie = admin
	if msg := r.refused(400, "POST", "/api/users", `{"name":"bob","ui":"read","password":"short"}`); !strings.Contains(msg, "at least 8") {
		t.Error(msg)
	}
	r.refused(400, "POST", "/api/users", `{"name":"bob","ui":"all"}`)
	r.refused(409, "POST", "/api/users", `{"name":"ann","ui":"read"}`)
	r.ok("POST", "/api/users", `{"name":"ann"}`, nil) // only for S3, where the key says who it is

	tokens := map[string]bool{}
	for _, control := range []string{"false", "true"} {
		made.Token = ""
		r.ok("PATCH", "/api/users/"+made.Key, `{"name":"ann","ui":"read","mounts":[{"bucket":"mine","write":true}],"control":`+control+`}`, nil)
		r.ok("POST", "/api/users/"+made.Key+"/token", "", &made)
		p, err := wire.ParsePartKey([]byte(made.Token + "\n"))
		if err != nil || !p.Is(wire.RoleMount) || !p.Is(wire.RoleNFS) || p.Is(wire.RoleAdmin) != (control == "true") {
			t.Fatalf("%v %v", p, err)
		}
		tokens[made.Token] = true
		if ks := r.cluster.State.Keys(); len(ks.IDs) != 1 || ks.Get(p.ID) == nil {
			t.Error("not the one key there is")
		}
	}
	var l []user
	r.ok("GET", "/api/users", "", &l)
	if i := slices.IndexFunc(l, func(u user) bool { return u.Key == made.Key }); i < 0 || l[i].Token != meta.TokenControl || l[i].UI != "read" {
		t.Errorf("%+v", l)
	}
	r.refused(404, "POST", "/api/users/nobody/token", "")
	r.ok("DELETE", "/api/users/"+made.Key+"/token", "", nil)
	r.refused(404, "DELETE", "/api/users/"+made.Key+"/token", "")
	for x := range tokens {
		if strings.Contains(r.log.String(), x) {
			t.Error("a token is in the log")
		}
	}
	if strings.Contains(r.log.String(), password) {
		t.Error("a password is in the log")
	}
}

// The first user comes from the configuration, and is a user like others then.
func TestFirstUser(t *testing.T) {
	r := newRig(t)
	r.refused(401, "POST", "/api/login", `{"name":"admin","password":"another one"}`)
	r.refused(401, "POST", "/api/login", `{"name":"paul","password":"`+password+`"}`)
	users := func() (l []user) { r.ok("GET", "/api/users", "", &l); return l }
	if r.login(); len(users()) != 1 {
		t.Fatalf("%+v", users())
	}
	admin := users()[0]
	if admin.Name != "admin" || admin.UI != meta.UIWrite || !admin.Admin {
		t.Errorf("%+v", admin)
	}
	r.login() // makes no second one
	const body = `{"name":"admin","ui":"%s","admin":true}`
	r.refused(409, "DELETE", "/api/users/"+admin.Key, "")
	r.refused(409, "PATCH", "/api/users/"+admin.Key, fmt.Sprintf(body, "read"))
	var got struct{ Secret string }
	if r.ok("POST", "/api/users/"+admin.Key+"/secret", "", &got); len(got.Secret) != 40 {
		t.Errorf("new secret %q", got.Secret)
	}
	got.Secret = ""
	if r.ok("PATCH", "/api/users/"+admin.Key, fmt.Sprintf(body, "write"), &got); got.Secret != "" {
		t.Error("a new secret that nobody asked for")
	}

	// Somebody else takes over. The configuration doesn't bring it back.
	r.user(meta.User{Name: "paul", UI: meta.UIWrite}, "PAUL")
	r.as("paul")
	r.ok("DELETE", "/api/users/"+admin.Key, "", nil)
	r.refused(401, "POST", "/api/login", `{"name":"admin","password":"`+password+`"}`)
	if l := users(); len(l) != 1 || l[0].Name != "paul" {
		t.Errorf("%+v", l)
	}

	// Unless nobody is left, which only the command line can do.
	if err := r.cl.DeleteUser(t.Context(), "PAUL"); err != nil {
		t.Fatal(err)
	}
	r.cookie = nil
	r.login()
}

func TestOwnPassword(t *testing.T) {
	r := newRig(t).login()
	admin := r.cookie
	var made struct{ Key string }
	r.ok("POST", "/api/users", `{"name":"ann","ui":"read","password":"the first one","grants":[{"bucket":"mine","write":true}]}`, &made)
	signIn := func(password string) {
		r.cookie = nil
		w := r.send("POST", "/api/login", `{"name":"ann","password":"`+password+`"}`)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		r.cookie = w.Result().Cookies()[0]
	}
	signIn("the first one")
	elsewhere := r.cookie
	signIn("the first one")
	r.refused(403, "POST", "/api/password", `{"was":"not it at all","password":"the second one"}`)
	r.refused(403, "POST", "/api/password", `{"password":"the second one"}`)
	r.refused(400, "POST", "/api/password", `{"was":"the first one","password":"short"}`)
	w := r.send("POST", "/api/password", `{"was":"the first one","password":"the second one"}`)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	r.cookie = w.Result().Cookies()[0]

	// This login goes on, the others don't, and the rights are as they were.
	r.ok("GET", "/api/overview", "", nil)
	mine := r.cookie
	r.cookie = elsewhere
	r.refused(401, "GET", "/api/overview", "")
	r.cookie = nil
	r.refused(401, "POST", "/api/password", `{"was":"the second one","password":"the third one"}`)
	r.refused(401, "POST", "/api/login", `{"name":"ann","password":"the first one"}`)
	signIn("the second one")
	r.cookie = admin
	var l []user
	r.ok("GET", "/api/users", "", &l)
	if l = slices.DeleteFunc(l, func(u user) bool { return u.Key != made.Key }); len(l) != 1 || l[0].UI != "read" || len(l[0].Grants) != 1 {
		t.Errorf("%+v", l)
	}

	// Nobody can try one after another.
	r.cookie = mine
	for n := 0; ; n++ {
		w := r.send("POST", "/api/password", `{"was":"a guess","password":"the third one"}`)
		if w.Code == 429 {
			break
		} else if w.Code != 403 || n > failsOne {
			t.Fatal(n, w.Code, w.Body)
		}
	}
	for _, x := range []string{"the first one", "the second one", "a guess"} {
		if strings.Contains(r.log.String(), x) {
			t.Error("a password is in the log")
		}
	}
}

func TestPageAndHeaders(t *testing.T) {
	r := newRig(t)
	for target, kind := range map[string]string{"/": "text/html", "/app.js": "text/javascript", "/app.css": "text/css", "/theme.js": "text/javascript", "/logo.svg": "image/svg+xml", "/alpine.min.js": "text/javascript"} {
		w := r.send("GET", target, "")
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), kind) || w.Body.Len() == 0 {
			t.Errorf("%s: %d %v", target, w.Code, w.Header())
		}
		p := w.Header().Get("Content-Security-Policy")
		if !strings.Contains(p, "default-src 'none'") || strings.Contains(p, "unsafe") {
			t.Errorf("%s: policy %q", target, p)
		}
		for _, h := range []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "ETag"} {
			if w.Header().Get(h) == "" {
				t.Errorf("%s: no %s", target, h)
			}
		}
		again := r.send("GET", target, "", func(q *http.Request) { q.Header.Set("If-None-Match", w.Header().Get("ETag")) })
		if again.Code != http.StatusNotModified {
			t.Errorf("%s again: %d", target, again.Code)
		}
	}
	if w := r.send("GET", "/nothing", ""); w.Code != 404 {
		t.Errorf("unknown page: %d", w.Code)
	}
}

// Nothing served may make the browser ask another host, or need what the
// policy forbids.
func TestNothingExternal(t *testing.T) {
	page := string(asset("assets/index.html"))
	for _, re := range []string{`(src|href|action)\s*=\s*"(https?:)?//`, `\sstyle\s*=`, `\son[a-z]+\s*=`, `<script(\s+defer)?>`, `x-html`} {
		if m := regexp.MustCompile(re).FindString(page); m != "" {
			t.Errorf("index.html has %q", m)
		}
	}
	if m := regexp.MustCompile(`url\(\s*['"]?(https?:)?//|@import`).FindString(string(asset("assets/app.css"))); m != "" {
		t.Errorf("app.css has %q", m)
	}
	if regexp.MustCompile(`['"\x60](https?:)?//[a-z]`).Match(asset("assets/app.js")) {
		t.Error("app.js names another host")
	}
	if regexp.MustCompile(`new Function|\beval\(|AsyncFunction`).Match(asset("assets/alpine.min.js")) {
		t.Error("alpine.min.js isn't the CSP build")
	}
}

var apiCalls = []struct{ method, target string }{
	{"GET", "/api/overview"}, {"GET", "/api/history?last=1h"}, {"GET", "/api/buckets"}, {"POST", "/api/buckets"}, {"PATCH", "/api/buckets/abc"},
	{"DELETE", "/api/buckets/abc"}, {"GET", "/api/buckets/abc/files"}, {"DELETE", "/api/buckets/abc/files?path=x"},
	{"GET", "/api/buckets/abc/download?path=x"}, {"GET", "/api/users"}, {"POST", "/api/users"},
	{"PUT", "/api/buckets/abc/files?name=x"}, {"POST", "/api/buckets/abc/folders?name=x"}, {"POST", "/api/buckets/abc/restore"}, {"GET", "/api/buckets/abc/snapshots"},
	{"POST", "/api/buckets/abc/snapshots"}, {"PUT", "/api/buckets/abc/snapshots"}, {"DELETE", "/api/buckets/abc/snapshots/x"},
	{"DELETE", "/api/buckets/abc/versions"}, {"GET", "/api/buckets/abc/lifecycle"}, {"PUT", "/api/buckets/abc/lifecycle"},
	{"POST", "/api/users/K/secret"}, {"POST", "/api/users/K/token"}, {"DELETE", "/api/users/K/token"}, {"PATCH", "/api/users/K"}, {"DELETE", "/api/users/K"}, {"POST", "/api/servers/s1/drain"}, {"POST", "/api/servers/s1/tags"}, {"POST", "/api/balance"}, {"POST", "/api/maintenance"},
	{"GET", "/api/buckets/abc"}, {"GET", "/api/buckets/abc/policy"}, {"PUT", "/api/buckets/abc/policy"}, {"DELETE", "/api/buckets/abc/policy"}, {"GET", "/api/users/K"}, {"POST", "/api/users/K/api-token"}, {"DELETE", "/api/servers/s1"},
}

func TestAuth(t *testing.T) {
	r := newRig(t)
	for _, c := range apiCalls {
		r.refused(401, c.method, c.target, "")
	}
	var sess session
	r.ok("GET", "/api/session", "", &sess)
	if sess.Version != "" {
		t.Error("the version is told without a cookie")
	}
	if sess.Authenticated {
		t.Error("authenticated without a cookie")
	}
	r.refused(401, "POST", "/api/login", `{"name":"admin","password":"wrong"}`)

	w := r.send("POST", "/api/login", `{"name":"admin","password":"`+password+`"}`)
	c := w.Result().Cookies()[0]
	if w.Code != 200 || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Secure || c.MaxAge <= 0 {
		t.Fatalf("cookie %+v", c)
	}
	tls := r.send("POST", "https://x/api/login", `{"name":"admin","password":"`+password+`"}`)
	if !tls.Result().Cookies()[0].Secure {
		t.Error("cookie over TLS isn't Secure")
	}

	// A changed cookie, one signed with another key, and nonsense.
	flipped := *c
	flipped.Value = "A" + c.Value[1:]
	if flipped.Value == c.Value {
		flipped.Value = "B" + c.Value[1:]
	}
	other := newAuth([]byte("another key"))
	for _, bad := range []*http.Cookie{&flipped, {Name: cookie, Value: other.token(login{until: time.Now().Add(time.Hour)})}, {Name: cookie, Value: "x"}} {
		r.cookie = bad
		r.refused(401, "GET", "/api/buckets", "")
	}
	r.cookie = c
	r.ok("GET", "/api/buckets", "", nil)

	// Signing out ends that login, even for a copy of the cookie.
	r.ok("POST", "/api/logout", "", nil)
	r.refused(401, "GET", "/api/buckets", "")
}

func TestLoginExpires(t *testing.T) {
	a := newAuth([]byte("k"))
	now := time.Now()
	a.now = func() time.Time { return now }
	tok := a.token(login{until: now.Add(loginLast)})
	if _, ok := a.valid(tok); !ok {
		t.Fatal("not valid")
	}
	now = now.Add(loginLast + time.Second)
	if _, ok := a.valid(tok); ok {
		t.Error("still valid after it ran out")
	}
}

func TestRateLimit(t *testing.T) {
	a := newAuth([]byte("k"))
	try := func(from, password string) (bool, time.Duration) {
		ok, retry, err := a.try(from, func() (bool, error) { return password == "p", nil })
		if err != nil {
			t.Fatal(err)
		}
		return ok, retry
	}
	now := time.Now()
	a.now = func() time.Time { return now }
	// One that couldn't be checked isn't counted.
	for range failsOne + 1 {
		if _, retry, err := a.try("10.0.0.1", func() (bool, error) { return false, io.EOF }); retry != 0 || err != io.EOF {
			t.Fatal(retry, err)
		}
	}
	for range failsOne {
		if ok, retry := try("10.0.0.1", "no"); ok || retry != 0 {
			t.Fatal(ok, retry)
		}
	}
	if ok, retry := try("10.0.0.1", "p"); ok || retry <= 0 {
		t.Error("the right password got through the limit", ok, retry)
	}
	if ok, _ := try("10.0.0.2", "p"); !ok {
		t.Error("another address is held back")
	}
	now = now.Add(failWindow)
	if ok, _ := try("10.0.0.1", "p"); !ok {
		t.Error("still held back after the window")
	}
	// Many addresses together are limited too.
	for n := range failsAll {
		try("h"+strconv.Itoa(n), "no")
	}
	if ok, retry := try("new", "p"); ok || retry <= 0 {
		t.Error("no limit over all addresses")
	}

	r := newRig(t)
	for range failsOne {
		r.refused(401, "POST", "/api/login", `{"name":"admin","password":"no"}`)
	}
	w := r.send("POST", "/api/login", `{"name":"admin","password":"`+password+`"}`)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || len(w.Result().Cookies()) != 0 {
		t.Errorf("%d %v", w.Code, w.Header())
	}

	q := httptest.NewRequest("GET", "/", nil)
	q.RemoteAddr = "[2001:db8:1:2:3:4:5:6]:99"
	if got := address(q); got != "2001:db8:1:2::/64" {
		t.Error(got)
	}
}

func TestCSRF(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"abc","copies":1}`, nil)
	for _, c := range apiCalls {
		if c.method == "GET" {
			continue
		}
		for name, change := range map[string]func(*http.Request){
			"no header":  func(q *http.Request) { q.Header.Del(Header) },
			"cross-site": func(q *http.Request) { q.Header.Set("Sec-Fetch-Site", "cross-site") },
			"same-site":  func(q *http.Request) { q.Header.Set("Sec-Fetch-Site", "same-site") },
		} {
			if w := r.send(c.method, c.target, `{}`, change); w.Code != 403 {
				t.Errorf("%s %s with %s: %d", c.method, c.target, name, w.Code)
			}
		}
	}
	if w := r.send("POST", "/api/login", `{}`, func(q *http.Request) { q.Header.Del(Header) }); w.Code != 403 {
		t.Error("login without the header:", w.Code)
	}
	// What a form on another site can send.
	w := r.send("POST", "/api/users", `{"name":"x"}`, func(q *http.Request) { q.Header.Set("Content-Type", "text/plain") })
	if w.Code != 400 {
		t.Error("text/plain:", w.Code)
	}
	var l []bucket
	r.ok("GET", "/api/buckets", "", &l)
	if len(l) != 1 {
		t.Error("something was changed", l)
	}
}

func TestBadRequests(t *testing.T) {
	r := newRig(t).login()
	for _, body := range []string{``, `{`, `[]`, `{"name":"abc","copies":1,"extra":1}`, `{"name":"abc","copies":1}{}`,
		`{"name":"abc","copies":1,"uid":-1}`, `{"name":"abc","copies":1,"uid":4294967296}`, `{"name":"abc","copies":10}`,
		`{"name":"abc","copies":0}`, `{"name":"abc","copies":1,"fileMode":"9"}`, `{"name":"abc","copies":1,"dirMode":"17777"}`,
		`{"name":"No Good","copies":1}`, `{"name":"../x","copies":1}`} {
		r.refused(400, "POST", "/api/buckets", body)
	}
	r.refused(413, "POST", "/api/buckets", `{"name":"`+strings.Repeat("a", maxBody)+`"}`)
	r.refused(413, "POST", "/api/login", `{"password":"`+strings.Repeat("a", maxBody)+`"}`)
	r.refused(400, "POST", "/api/users", `{"name":" "}`)
	r.refused(400, "POST", "/api/users", `{"name":"a","grants":[{"bucket":"x"},{"bucket":"x","write":true}]}`)
	r.refused(404, "PATCH", "/api/users/nobody", `{"name":"a"}`)
	r.refused(404, "DELETE", "/api/users/nobody", "")
	r.refused(404, "DELETE", "/api/buckets/nothing", "")
	r.refused(404, "PATCH", "/api/buckets/nothing", `{"copies":2}`)
	r.refused(404, "GET", "/api/buckets/nothing/files", "")
	r.refused(404, "POST", "/api/servers/s9/drain", `{"drain":true}`)
	r.refused(400, "POST", "/api/servers/s1/drain", `{}`)
	r.refused(400, "POST", "/api/balance", `{}`)
	r.refused(400, "POST", "/api/maintenance", `{}`)
	if w := r.send("PUT", "/api/buckets", "{}"); w.Code != 405 || w.Header().Get("Allow") != "GET, POST" {
		t.Error("PUT:", w.Code)
	}
}

func TestBuckets(t *testing.T) {
	r := newRig(t).login()
	var l []bucket
	r.ok("GET", "/api/buckets", "", &l)
	if l == nil || len(l) != 0 {
		t.Fatal("want an empty list, not", l)
	}
	var b bucket
	r.ok("POST", "/api/buckets", `{"name":"media","copies":2,"uid":1000,"gid":100,"fileMode":"0640","dirMode":"2750"}`, &b)
	if b.Copies != 2 || b.UID != 1000 || b.GID != 100 || b.FileMode != "0640" || b.DirMode != "2750" {
		t.Errorf("%+v", b)
	}
	r.refused(409, "POST", "/api/buckets", `{"name":"media","copies":2}`)
	r.ok("PATCH", "/api/buckets/media", `{"copies":3}`, &b)
	if b.Copies != 3 || b.Writes != 2 {
		t.Error(b)
	}
	r.ok("PATCH", "/api/buckets/media", `{"copies":3,"writeCopies":3}`, &b)
	if b.Copies != 3 || b.Writes != 3 {
		t.Error(b)
	}
	r.refused(400, "PATCH", "/api/buckets/media", `{"copies":2,"writeCopies":3}`)
	r.refused(400, "PATCH", "/api/buckets/media", `{"copies":2,"writeCopies":-1}`)
	r.refused(400, "PATCH", "/api/buckets/media", `{"rule":"3 ssd"}`) // no such tag
	r.refused(400, "PATCH", "/api/buckets/media", `{"rule":"many"}`)
	r.refused(400, "POST", "/api/servers/s1/tags", `{}`)
	r.refused(400, "POST", "/api/servers/s1/tags", `{"tags":["a+b"]}`)
	r.refused(404, "POST", "/api/servers/s9/tags", `{"tags":["ssd"]}`)
	r.ok("POST", "/api/servers/s1/tags", `{"tags":["old","hdd"]}`, nil)
	r.ok("POST", "/api/servers/s1/tags", `{"tags":["hdd","dc=mel"]}`, nil)
	r.ok("POST", "/api/servers/s1/tags", `{"disk":"disk-s1","tags":["ssd"]}`, nil)
	var o overview
	r.ok("GET", "/api/overview", "", &o)
	if s := o.Servers[0]; !slices.Equal(s.Tags, []string{"dc=mel", "hdd"}) || !slices.Equal(s.Disks[0].Tags, []string{"ssd"}) {
		t.Errorf("tags %+v", s)
	}
	r.ok("PATCH", "/api/buckets/media", `{"rule":"1 ssd+dc=mel, 2","writeCopies":2,"archive":{"rule":"3","after":3600}}`, &b)
	if b.Rule != "1 ssd+dc=mel, 2" || b.Copies != 3 || b.Archive == nil || b.Archive.Rule != "3" || b.Archive.After != 3600 {
		t.Errorf("%+v %+v", b, b.Archive)
	}
	r.ok("PATCH", "/api/buckets/media", `{"rule":"3","archive":{"rule":""}}`, &b)
	if b.Rule != "3" || b.Archive != nil {
		t.Errorf("%+v", b)
	}
	r.put("media", "a.txt", []byte("hello"))
	r.ok("GET", "/api/buckets", "", &l)
	if len(l) != 1 || l[0].Items != 1 || l[0].Bytes != 5 {
		t.Errorf("%+v", l)
	}
	if msg := r.refused(409, "DELETE", "/api/buckets/media", ""); !strings.Contains(msg, "empty") {
		t.Error(msg)
	}
	r.ok("DELETE", "/api/buckets/media/files?path=a.txt", "", nil)
	r.ok("DELETE", "/api/buckets/media", "", nil)
	r.ok("GET", "/api/buckets", "", &l)
	if len(l) != 0 {
		t.Error(l)
	}
}

func TestVersionsAndLocks(t *testing.T) {
	r := newRig(t).login()
	var b bucket
	r.refused(400, "POST", "/api/buckets", `{"name":"media","copies":2,"versioning":"suspended"}`)
	r.refused(400, "POST", "/api/buckets", `{"name":"media","copies":2,"lock":{"mode":"compliance"}}`)
	r.ok("POST", "/api/buckets", `{"name":"locks","copies":2,"lock":{"mode":"governance","days":30}}`, &b)
	if b.Versioning != "on" || b.Lock == nil || b.Lock.Mode != "governance" || b.Lock.Days != 30 {
		t.Errorf("%+v %+v", b, b.Lock)
	}
	r.refused(403, "PATCH", "/api/buckets/locks", `{"copies":2,"versioning":"suspended"}`)
	r.ok("PATCH", "/api/buckets/locks", `{"copies":2,"lock":{}}`, &b)
	if b.Lock == nil || b.Lock.Mode != "" {
		t.Errorf("%+v", b.Lock)
	}
	r.ok("POST", "/api/buckets", `{"name":"media","copies":2}`, &b)
	if b.Versioning != "off" || b.Lock != nil {
		t.Errorf("%+v", b)
	}
	r.refused(400, "PATCH", "/api/buckets/media", `{"copies":2,"versioning":"suspended"}`)
	r.refused(400, "PATCH", "/api/buckets/media", `{"copies":2,"lock":{}}`)
	r.ok("PATCH", "/api/buckets/media", `{"copies":2,"versioning":"on"}`, &b)
	if b.Versioning != "on" {
		t.Errorf("%+v", b)
	}
	// What is replaced and deleted here is kept as well.
	r.ok("PUT", "/api/buckets/media/files?name=a.txt", "hello", nil)
	r.ok("PUT", "/api/buckets/media/files?name=a.txt&replace=1", "hello again", nil)
	r.ok("DELETE", "/api/buckets/media/files?path=a.txt", "", nil)
	var l []bucket
	r.ok("GET", "/api/buckets", "", &l)
	if b = l[1]; b.Items != 0 || b.Old != 3 || b.OldBytes != 16 {
		t.Errorf("%+v", b)
	}
	r.refused(409, "DELETE", "/api/buckets/media", "")
	var gone struct{ Deleted, Locked int }
	r.ok("DELETE", "/api/buckets/media/versions", "", &gone)
	if gone.Deleted != 3 || gone.Locked != 0 {
		t.Errorf("%+v", gone)
	}
	r.ok("DELETE", "/api/buckets/media", "", nil)
}

func TestLifecycle(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"media","copies":2}`, nil)
	var l []lifeRule
	r.ok("GET", "/api/buckets/media/lifecycle", "", &l)
	if l == nil || len(l) != 0 {
		t.Errorf("%+v", l)
	}
	set := `[{"name":"a","prefix":"logs/","days":30,"oldDays":7,"oldKeep":2,"uploads":3},{"name":"b","from":"2030-01-02","tags":{"k":"v"},"min":5}]`
	r.ok("PUT", "/api/buckets/media/lifecycle", set, &l)
	r.ok("GET", "/api/buckets/media/lifecycle", "", &l)
	if len(l) != 2 || l[0].Days != 30 || l[0].OldKeep != 2 || l[0].Which != "logs/*" || l[1].From != "2030-01-02" || l[1].Tags["k"] != "v" || l[1].Min != 5 {
		t.Errorf("%+v", l)
	}
	for _, bad := range []string{`[{"name":"a"}]`, `[{"name":"a","from":"soon"}]`, `[{"name":"a","days":1},{"name":"a","days":1}]`, `{}`} {
		r.refused(400, "PUT", "/api/buckets/media/lifecycle", bad)
	}
	r.refused(404, "PUT", "/api/buckets/none/lifecycle", `[]`)
	r.refused(404, "GET", "/api/buckets/none/lifecycle", "")
	r.ok("PUT", "/api/buckets/media/lifecycle", `[]`, &l)
	if len(l) != 0 {
		t.Errorf("%+v", l)
	}
}

func TestFilesAndHostileNames(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"media","copies":2}`, nil)
	names := []string{
		"<script>alert(1)",
		`<img src=x onerror=alert(1)>`,
		`quote".txt`,
		`semi;colon=and&amp+plus %41 #hash ?q`,
		"new\nline\r\nSet-Cookie: x=1",
		"rtl‮gpj.exe",
		"not\xffutf8",
		"back\\slash",
		"Ünï – 名前",
		"...",
		strings.Repeat("n", 255),
	}
	big := bytes.Repeat([]byte("0123456789"), 5000) // several chunks
	for _, n := range names {
		r.put("media", "dir & <b>/"+n, big)
	}
	var top folder
	r.ok("GET", "/api/buckets/media/files", "", &top)
	if len(top.Entries) != 1 || top.Entries[0].Kind != "dir" || top.Entries[0].Name != "dir & <b>" {
		t.Fatalf("%+v", top)
	}
	dir := top.Entries[0].Key
	w := r.send("GET", "/api/buckets/media/files?path="+dir, "")
	if w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte("<img")) || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	var f folder
	if err := json.Unmarshal(w.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Entries) != len(names) || len(f.Crumbs) != 1 || f.Crumbs[0].Path != dir {
		t.Fatalf("%d entries, crumbs %+v", len(f.Entries), f.Crumbs)
	}
	seen := map[string]bool{}
	for _, e := range f.Entries {
		raw, err := url.QueryUnescape(e.Key)
		if err != nil {
			t.Fatal(err)
		}
		seen[raw] = true
		if strings.ContainsAny(e.Name, "\n\r\u202e") {
			t.Errorf("shown as it is: %q", e.Name)
		}
		if e.Size != uint64(len(big)) || e.UID != 7 || e.GID != 8 || e.Mode != "rw-r--r--" || e.Mtime == 0 {
			t.Errorf("%+v", e)
		}
		d := r.send("GET", "/api/buckets/media/download?path="+dir+"/"+e.Key, "")
		if d.Code != 200 || !bytes.Equal(d.Body.Bytes(), big) {
			t.Errorf("download %q: %d, %d bytes", raw, d.Code, d.Body.Len())
			continue
		}
		h := d.Header()
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Type") != "application/octet-stream" ||
			!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || h.Get("Content-Length") != strconv.Itoa(len(big)) {
			t.Errorf("headers %v", h)
		}
		cd := h.Get("Content-Disposition")
		kind, params, err := mime.ParseMediaType(cd)
		if err != nil || kind != "attachment" || params["filename"] == "" || strings.ContainsAny(cd, "\r\n") {
			t.Errorf("disposition of %q: %q %v", raw, cd, err)
		}
	}
	for _, n := range names {
		if !seen[n] {
			t.Errorf("%q didn't come back", n)
		}
	}
	for _, e := range f.Entries {
		r.ok("DELETE", "/api/buckets/media/files?path="+dir+"/"+e.Key, "", nil)
	}
	// The folder was only there for the files, as S3 has it.
	r.ok("GET", "/api/buckets/media/files", "", &top)
	if len(top.Entries) != 0 {
		t.Errorf("%+v", top.Entries)
	}
}

func TestPathsAndKinds(t *testing.T) {
	r := newRig(t).login()
	ctx := context.Background()
	b, err := r.cl.CreateBucket(ctx, &meta.CreateBucket{Name: "media", Copies: 1})
	if err != nil {
		t.Fatal(err)
	}
	// As NFS would make them: a folder that stays, and a link.
	d, err := r.cl.Make(ctx, &meta.Make{Parent: b.Root, Name: "d", Kind: meta.Dir, Mode: 01777})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.cl.Make(ctx, &meta.Make{Parent: d.Ino, Name: "l", Kind: meta.Symlink, Target: "/etc/passwd"}); err != nil {
		t.Fatal(err)
	}
	r.put("media", "d/empty", nil)
	var f folder
	r.ok("GET", "/api/buckets/media/files?path=d", "", &f)
	if len(f.Entries) != 2 || f.Entries[1].Kind != "link" || f.Entries[1].Target != "/etc/passwd" {
		t.Fatalf("%+v", f.Entries)
	}
	var top folder
	r.ok("GET", "/api/buckets/media/files", "", &top)
	if top.Entries[0].Mode != "rwxrwxrwt" {
		t.Error(top.Entries[0].Mode)
	}
	if w := r.send("GET", "/api/buckets/media/download?path=d/empty", ""); w.Code != 200 || w.Body.Len() != 0 {
		t.Error("empty file:", w.Code, w.Body)
	}
	r.refused(400, "GET", "/api/buckets/media/download?path=d/l", "")
	r.refused(400, "GET", "/api/buckets/media/download?path=d", "")
	r.refused(400, "GET", "/api/buckets/media/download", "")
	r.refused(400, "GET", "/api/buckets/media/files?path=d/empty", "")
	r.refused(409, "DELETE", "/api/buckets/media/files?path=d", "")
	r.refused(400, "DELETE", "/api/buckets/media/files", "")
	r.refused(404, "DELETE", "/api/buckets/media/files?path=d/none", "")
	for _, p := range []string{"..", "d/..", "d//empty", "/d", "d/", "d%2F..", "d%00"} {
		r.refused(404, "GET", "/api/buckets/media/files?path="+p, "")
	}
	r.ok("DELETE", "/api/buckets/media/files?path=d/l", "", nil)
	r.ok("DELETE", "/api/buckets/media/files?path=d/empty", "", nil)
	r.ok("GET", "/api/buckets/media/files?path=d", "", &f)
	if len(f.Entries) != 0 {
		t.Error(f.Entries)
	}
}

func TestListingPages(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"media","copies":1}`, nil)
	for n := range 501 {
		r.put("media", "f"+strconv.Itoa(1000+n), nil)
	}
	var a, b folder
	r.ok("GET", "/api/buckets/media/files", "", &a)
	if len(a.Entries) != 500 || a.Next == "" {
		t.Fatal(len(a.Entries), a.Next)
	}
	r.ok("GET", "/api/buckets/media/files?after="+a.Next, "", &b)
	if len(b.Entries) != 1 || b.Next != "" || b.Entries[0].Name != "f1500" {
		t.Fatalf("%+v", b)
	}
}

// Access over S3 and with mounts are two things, and each key is only there for
// who has a use for it.
func TestS3AndMounts(t *testing.T) {
	r := newRig(t).login()
	var s3, mounts map[string]string
	r.ok("POST", "/api/users", `{"name":"ann","grants":[{"bucket":"mine","write":true}]}`, &s3)
	if s3["secret"] == "" {
		t.Error("no secret for S3")
	}
	if msg := r.refused(400, "POST", "/api/users/"+s3["key"]+"/token", ""); !strings.Contains(msg, "nothing to use a token for") {
		t.Error(msg)
	}
	r.ok("POST", "/api/users", `{"name":"bob","mounts":[{"bucket":"mine"}]}`, &mounts)
	if mounts["secret"] != "" {
		t.Error("a secret without S3")
	}
	r.ok("POST", "/api/users/"+mounts["key"]+"/token", "", nil)
	r.refused(400, "POST", "/api/users/"+mounts["key"]+"/secret", "")
	r.cluster.State.View(func(v *meta.View) error {
		for key, want := range map[string][2]bool{s3["key"]: {true, false}, mounts["key"]: {false, true}} {
			u, ok := v.User(key)
			if !ok || u.May("mine", false) != want[0] || u.MayMount("mine") != want[1] {
				t.Errorf("%+v", u)
			}
		}
		return nil
	})
	if len(r.cluster.State.Keys().IDs) != 1 {
		t.Error("no token")
	}
	// The token goes with the last use for it.
	for n, want := range []bool{true, false} { // the secret is shown with the first access over S3
		var now struct{ Secret string }
		r.ok("PATCH", "/api/users/"+mounts["key"], `{"name":"bob","grants":[{"bucket":"mine"}],"mounts":[]}`, &now)
		if (now.Secret != "") != want {
			t.Error("the secret", n, now.Secret != "")
		}
	}
	if len(r.cluster.State.Keys().IDs) != 0 {
		t.Error("the token is still there")
	}
	r.refused(400, "POST", "/api/users", `{"name":"a","mounts":[{"bucket":"x"},{"bucket":"x"}]}`)
}

func TestUsers(t *testing.T) {
	r := newRig(t).login()
	var made map[string]string
	r.ok("POST", "/api/users", `{"name":"bob","grants":[{"bucket":"media","write":true}]}`, &made)
	key, secret := made["key"], made["secret"]
	if key == "" || len(secret) < 20 {
		t.Fatal(made)
	}
	signing := func() []byte {
		k, err := r.cl.SigningKey(context.Background(), &meta.QSigningKey{AccessKey: key, Date: "d", Region: "r", Service: "s3"})
		if err != nil {
			t.Fatal(err)
		}
		return k.Key
	}
	before := signing()

	w := r.send("GET", "/api/users", "")
	if strings.Contains(w.Body.String(), secret) || strings.Contains(strings.ToLower(w.Body.String()), "secret") {
		t.Error("the list has a secret:", w.Body)
	}
	var l []user
	r.ok("GET", "/api/users", "", &l)
	l = slices.DeleteFunc(l, func(u user) bool { return u.Name == "admin" })
	if len(l) != 1 || l[0].Name != "bob" || len(l[0].Grants) != 1 || !l[0].Grants[0].Write {
		t.Fatalf("%+v", l)
	}
	w = r.send("PATCH", "/api/users/"+key, `{"name":"rob","admin":true,"grants":[]}`)
	if w.Code != 200 || strings.Contains(w.Body.String(), secret) {
		t.Fatal(w.Code, w.Body)
	}
	r.ok("GET", "/api/users", "", &l)
	l = slices.DeleteFunc(l, func(u user) bool { return u.Name == "admin" })
	if len(l) != 1 || l[0].Name != "rob" || !l[0].Admin || len(l[0].Grants) != 0 || l[0].Key != key {
		t.Fatalf("%+v", l)
	}
	if !bytes.Equal(before, signing()) {
		t.Error("changing the user changed its secret")
	}
	r.ok("DELETE", "/api/users/"+key, "", nil)
	r.ok("GET", "/api/users", "", &l)
	l = slices.DeleteFunc(l, func(u user) bool { return u.Name == "admin" })
	if len(l) != 0 {
		t.Error(l)
	}
	if strings.Contains(r.log.String(), secret) || strings.Contains(r.log.String(), password) {
		t.Error("a secret was logged:", r.log.String())
	}
}

func TestOverviewAndDrain(t *testing.T) {
	r := newRig(t).login()
	var o overview
	r.ok("GET", "/api/overview", "", &o)
	if len(o.Masters) != 1 || o.Masters[0].Mode != "active" || len(o.Servers) != 4 || len(o.Servers[0].Disks) != 1 ||
		o.Servers[0].Disks[0].Free == 0 || len(o.Alerts) != 0 {
		t.Fatalf("%+v", o)
	}
	r.ok("POST", "/api/servers/s2/drain", `{"drain":true}`, nil)
	r.ok("GET", "/api/overview", "", &o)
	if !o.Servers[1].Draining || len(o.Alerts) != 1 || o.Alerts[0].Level != "warn" {
		t.Fatalf("%+v", o.Alerts)
	}
	r.ok("POST", "/api/servers/s2/drain", `{"drain":false}`, nil)
	r.ok("GET", "/api/overview", "", &o)
	if o.Servers[1].Draining {
		t.Error("still draining")
	}
	// One disk alone.
	r.refused(404, "POST", "/api/servers/s2/drain", `{"drain":true,"disk":"other"}`)
	for _, on := range []bool{true, false} {
		r.ok("POST", "/api/servers/s2/drain", fmt.Sprintf(`{"drain":%v,"disk":"disk-s2"}`, on), nil)
		r.ok("GET", "/api/overview", "", &o)
		if o.Servers[1].Draining || o.Servers[1].Disks[0].Draining != on || o.Servers[0].Disks[0].Draining {
			t.Errorf("draining a disk %v: %+v", on, o.Servers[1])
		}
	}
}

func TestSummarise(t *testing.T) {
	st := &meta.Status{
		Masters: []meta.MasterStatus{
			{ID: "m1", Mode: "following", Reachable: true, LastIndex: 100, Second: "10.1.0.1:7700"},
			{ID: "m2", Mode: "recovering", Reachable: true, LastIndex: 90},
			{ID: "m3", Mode: "active", Reachable: false, LastIndex: 40},
		},
		Servers: []meta.ServerStatus{
			{Server: meta.Server{ID: "s1"}, Second: "10.1.0.2:7700", Up: false, DiskStats: []meta.DiskStatus{{Up: true}}},
			{Server: meta.Server{ID: "s2"}, Up: true, DiskStats: []meta.DiskStatus{
				{Path: "/a", Error: "broken"}, {Path: "/b"}, {Path: "/c", Up: true, Total: 100, Free: 5}}},
		},
		Repair: meta.RepairStatus{Lost: 1, Under: 2, LostExamples: []string{"abc"}},
	}
	o := summarise(st)
	var text []string
	warned := false
	for _, a := range o.Alerts {
		text = append(text, a.Text)
		warned = warned || a.Level == "warn"
		if warned && a.Level == "bad" {
			t.Error("a problem after a warning")
		}
	}
	all := strings.Join(text, "\n")
	for _, want := range []string{"1 chunk is lost", "2 chunks have too few", "m3 can't be reached", "m2 is recovering",
		"No master is active", "s1 is down", "/a on s2: broken", "/b on s2 is down", "/c on s2 is over 90%"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in:\n%s", want, all)
		}
	}
	if o.Masters[0].Storage != "10.1.0.1:7700" || o.Masters[1].Storage != "" || o.Servers[0].Storage != "10.1.0.2:7700" || o.Servers[1].Storage != "" {
		t.Errorf("addresses on the storage network: %+v %+v", o.Masters, o.Servers)
	}
	if o.Masters[2].Behind != 60 || o.Masters[0].Behind != 0 || o.Servers[0].Disks[0].Up || o.Repair.Checked != 0 {
		t.Errorf("%+v", o)
	}
}

// What the active master keeps track of has a time, and is said once.
func TestSummariseAlerts(t *testing.T) {
	const since = int64(1_800_000_000) * 1e9
	of := func(key, level string, change func(*meta.Alert)) meta.Alert {
		kind, _, _ := strings.Cut(key, "/")
		a := meta.Alert{Key: key, Kind: kind, Level: level, Text: "Told: " + key, Since: since, Raised: since}
		if change != nil {
			change(&a)
		}
		return a
	}
	o := summarise(&meta.Status{
		Masters: []meta.MasterStatus{{ID: "m1", Mode: "active", Reachable: true}},
		Servers: []meta.ServerStatus{{Server: meta.Server{ID: "s1"}}, {Server: meta.Server{ID: "s2"}, Up: true, DiskStats: []meta.DiskStatus{{Path: "/c", Up: true, Total: 100, Free: 1}}}},
		Alerts: []meta.Alert{
			of("server/s1", "bad", nil),
			of("server/s2", "bad", nil), // it is back already
			of("diskfull/s2 /c", "bad", nil),
			of("quota/a", "warn", nil),
			of("quota/b", "warn", func(a *meta.Alert) { a.Raised = 0 }),
			of("snapshot/c", "warn", func(a *meta.Alert) { a.Ending = true }),
			of("stuck/", "bad", nil),
		}})
	want := []alert{
		{"bad", "Chunk server s1 is down.", since / 1e6},
		{"bad", "Disk /c on s2 is over 90% full.", since / 1e6},
		{"bad", "Told: stuck/", since / 1e6},
		{"warn", "Told: quota/a", since / 1e6},
	}
	if !slices.Equal(o.Alerts, want) {
		t.Errorf("%+v\nnot\n%+v", o.Alerts, want)
	}
}

func TestClusterNotAnswering(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"media","copies":1}`, nil)
	r.put("media", "a", bytes.Repeat([]byte("x"), 10000))

	// What fails is changed while requests that were given up may still run.
	var failing atomic.Pointer[func(string) error]
	set := func(f func(string) error) { failing.Store(&f) }
	r.cluster.Fail = func(what string) error {
		if f := failing.Load(); f != nil {
			return (*f)(what)
		}
		return nil
	}
	// Chunks that can't be read: an error, not an empty or short 200.
	set(func(what string) error {
		if strings.HasPrefix(what, "get:") {
			return io.ErrClosedPipe
		}
		return nil
	})
	// The files were just written, so a client that has not cached them.
	other := r.cluster.Client("ui2")
	defer other.Close()
	h := New(other, Options{Password: password})
	saved, cookie := r.h, r.cookie
	r.h, r.cookie = h, nil
	r.login()
	short := func(q *http.Request) {
		ctx, cancel := context.WithTimeout(q.Context(), 300*time.Millisecond)
		t.Cleanup(cancel)
		*q = *q.WithContext(ctx)
	}
	if w := r.send("GET", "/api/buckets/media/download?path=a", "", short); w.Code != 503 || w.Header().Get("Content-Disposition") != "" {
		t.Errorf("download: %d %v %s", w.Code, w.Header(), w.Body)
	}
	r.h, r.cookie = saved, cookie

	set(func(string) error { return &meta.Error{Code: meta.Unavailable, Text: "no master"} })
	for _, c := range []struct{ method, target, body string }{
		{"GET", "/api/overview", ""}, {"GET", "/api/buckets", ""}, {"GET", "/api/users", ""},
		{"POST", "/api/servers/s1/drain", `{"drain":true}`},
	} {
		if w := r.send(c.method, c.target, c.body, short); w.Code != 503 {
			t.Errorf("%s: %d %s", c.target, w.Code, w.Body)
		}
	}

	// A change whose answer was lost: it isn't said to have failed.
	set(func(what string) error {
		if what == "after:command:server-drain" {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
	w := r.send("POST", "/api/servers/s1/drain", `{"drain":true}`, short)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "may or may not") {
		t.Errorf("unknown: %d %s", w.Code, w.Body)
	}
	set(func(string) error { return nil })
}

func TestHistory(t *testing.T) {
	h := &history{}
	status := func(sec int, instance string, read, written uint64, up bool) *meta.Status {
		return &meta.Status{Masters: []meta.MasterStatus{{ID: "m1", Mode: "active", Reachable: true}},
			Servers: []meta.ServerStatus{{Server: meta.Server{ID: "s1"}, Up: up, DiskStats: []meta.DiskStatus{{Used: 500, Up: up}},
				Traffic: meta.Traffic{Instance: instance, Uptime: int64(sec) * 1e9, Read: read, Written: written, Reads: read / 10, Writes: written / 100}}}}
	}
	at := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	step := func(st *meta.Status) sample {
		h.add(at, st)
		at = at.Add(5 * time.Second)
		return h.fine[len(h.fine)-1]
	}
	if s := step(status(100, "x", 1000, 0, true)); !math.IsNaN(s.read) || s.used != 500 || s.health != good {
		t.Errorf("the first: %+v", s)
	}
	if s := step(status(104, "x", 5000, 400, true)); s.read != 1000 || s.written != 100 || s.reads != 100 || s.writes != 1 {
		t.Errorf("by its own clock: %+v", s)
	}
	if s := step(status(104, "x", 5000, 400, true)); s.read != 1000 {
		t.Errorf("nothing new was said: %+v", s)
	}
	if s := step(status(2, "y", 600, 0, true)); s.read != 300 || s.written != 0 {
		t.Errorf("restarted: %+v", s)
	}
	if s := step(status(2, "y", 600, 0, false)); s.read != 0 && !math.IsNaN(s.read) || s.health != wrong {
		t.Errorf("down: %+v", s)
	}
	if s := step(nil); s.health != silent || !math.IsNaN(s.used) {
		t.Errorf("no answer: %+v", s)
	}
	p := h.since(at, 15*time.Minute)
	if n := len(p.At); n != 6 || len(p.Read) != n || len(p.Reads) != n || len(p.Writes) != n || len(p.Under) != n || p.Used[5] != nil || p.Health[5] != silent {
		t.Errorf("%+v", p)
	}
	for sec := 10; at.Before(time.Date(2026, 1, 3, 5, 0, 0, 0, time.UTC)); sec += 5 {
		step(status(sec, "y", uint64(sec)*1000, 0, true))
	}
	if len(h.fine) > 721 || len(h.coarse) > 1441 || len(h.minute) > 12 {
		t.Errorf("kept %d, %d, %d", len(h.fine), len(h.coarse), len(h.minute))
	}
	for _, d := range []time.Duration{15 * time.Minute, time.Hour, 24 * time.Hour} {
		p := h.since(at, d)
		if n := len(p.At); n < 170 || n > points+1 || *p.Read[n-1] != 1000 || p.At[0] < at.Add(-d).UnixMilli() {
			t.Errorf("%v: %d points", d, n)
		}
		if !slices.IsSorted(p.At) {
			t.Errorf("%v: not in order", d)
		}
	}

	r := newRig(t).login()
	r.refused(400, "GET", "/api/history?last=2y", "")
	var got past
	r.ok("GET", "/api/history?last=1h", "", &got)
	if got.Seconds != 3600 || got.At == nil {
		t.Errorf("%+v", got)
	}
}
