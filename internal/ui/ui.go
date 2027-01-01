// Package ui is the web pages of a SennitFS cluster and the JSON API behind them.
// Everything it serves is built into the binary; a page it serves asks nothing
// of any other host.
package ui

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

//go:embed assets/index.html assets/app.js assets/theme.js assets/logo.svg assets/app.css assets/alpine.min.js assets/apidocs
var assets embed.FS

// Options is how the UI is set up.
type Options struct {
	// Context ends the taking of samples for the graphs. With none, none are
	// taken.
	Context context.Context
	// Every is how often one is taken (5s).
	Every  time.Duration
	Logger *slog.Logger
	// Name and Password are for the first user who may do everything: see first.
	// The name is "admin" unless given. With no password none is made here.
	Name, Password string
	// SessionKey signs the login cookies. With the same key on
	// several servers, or after a restart, a login stays good. Random if empty.
	SessionKey []byte
}

const (
	maxBody = 64 << 10         // of a request
	wait    = 15 * time.Second // for a change or a read
	// statusWait is short, so that a cluster not answering shows soon.
	statusWait = 4 * time.Second
)

type server struct {
	c        *client.Client
	log      *slog.Logger
	auth     *auth
	name     string    // of the first user
	password *[32]byte // its hash, nil if there is none
	known    known
	past     *history
}

// csp allows only what this server itself sends: no inline script or style,
// no eval (Alpine's CSP build is used), nothing from elsewhere.
const csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// New serves the pages and, under /api/, the API.
func New(c *client.Client, o Options) http.Handler {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Name == "" {
		o.Name = "admin"
	}
	key := o.SessionKey
	if len(key) == 0 {
		key = make([]byte, 32)
		rand.Read(key)
	}
	h := hmac.New(sha256.New, key)
	io.WriteString(h, "sennit ui login")
	s := &server{c: c, log: o.Logger, auth: newAuth(h.Sum(nil)), name: o.Name, past: &history{}}
	if o.Password != "" {
		h := sha256.Sum256([]byte(o.Password))
		s.password = &h
	}
	if o.Context != nil {
		if o.Every <= 0 {
			o.Every = 5 * time.Second
		}
		go s.watch(o.Context, o.Every)
	}
	return s.handler()
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	static := func(pattern, file, kind string) {
		b := asset("assets/" + file)
		tag := etag(b)
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", kind)
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("ETag", tag)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
		})
	}
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	static("GET /{$}", "index.html", "text/html; charset=utf-8")
	static("GET /app.js", "app.js", "text/javascript; charset=utf-8")
	static("GET /theme.js", "theme.js", "text/javascript; charset=utf-8")
	static("GET /logo.svg", "logo.svg", "image/svg+xml")
	static("GET /app.css", "app.css", "text/css; charset=utf-8")
	static("GET /alpine.min.js", "alpine.min.js", "text/javascript; charset=utf-8")

	mux.HandleFunc("GET /api/session", s.getSession)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("POST /api/password", s.changePassword)

	api := func(pattern string, fn func(http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			p, err := s.who(r)
			switch {
			case err != nil:
			case p == nil:
				unknownPerson(w, r)
				return
			// Who may only look asks for nothing but to be shown something.
			case !p.write && (r.Method != http.MethodGet || strings.HasPrefix(r.URL.Path, "/api/users")):
				err = readOnly
			default:
				err = fn(w, r.WithContext(context.WithValue(r.Context(), personKey{}, p)))
			}
			if err != nil {
				s.fail(w, r, err)
			} else if r.Method != http.MethodGet {
				s.log.Info("ui change", "by", p.name, "api", p.token, "method", r.Method, "path", r.URL.Path)
			}
		})
	}
	api("GET /api/overview", s.overview)
	api("GET /api/history", s.history)
	api("GET /api/buckets", s.buckets)
	api("POST /api/buckets", s.createBucket)
	api("GET /api/buckets/{bucket}", s.getBucket)
	api("PATCH /api/buckets/{bucket}", s.updateBucket)
	api("DELETE /api/buckets/{bucket}", s.deleteBucket)
	api("DELETE /api/buckets/{bucket}/versions", s.deleteVersions)
	api("GET /api/buckets/{bucket}/lifecycle", s.lifecycle)
	api("PUT /api/buckets/{bucket}/lifecycle", s.setLifecycle)
	api("GET /api/buckets/{bucket}/policy", s.policy)
	api("PUT /api/buckets/{bucket}/policy", s.setPolicy)
	api("DELETE /api/buckets/{bucket}/policy", s.deletePolicy)
	api("GET /api/buckets/{bucket}/files", s.files)
	api("DELETE /api/buckets/{bucket}/files", s.deleteFile)
	api("GET /api/buckets/{bucket}/download", s.download)
	api("PUT /api/buckets/{bucket}/files", s.upload)
	api("POST /api/buckets/{bucket}/folders", s.makeFolder)
	api("POST /api/buckets/{bucket}/restore", s.restore)
	api("GET /api/buckets/{bucket}/snapshots", s.snapshots)
	api("POST /api/buckets/{bucket}/snapshots", s.takeSnapshot)
	api("PUT /api/buckets/{bucket}/snapshots", s.setSchedule)
	api("DELETE /api/buckets/{bucket}/snapshots/{name}", s.deleteSnapshot)
	api("GET /api/users", s.users)
	api("POST /api/users", s.createUser)
	api("GET /api/users/{key}", s.getUser)
	api("PATCH /api/users/{key}", s.updateUser)
	api("DELETE /api/users/{key}", s.deleteUser)
	api("POST /api/users/{key}/token", s.createToken)
	api("POST /api/users/{key}/secret", s.createSecret)
	api("DELETE /api/users/{key}/token", s.deleteToken)
	api("POST /api/users/{key}/api-token", s.createAPIToken)
	api("DELETE /api/servers/{id}", s.forget)
	api("POST /api/servers/{id}/drain", s.drain)
	api("POST /api/servers/{id}/tags", s.tag)
	api("POST /api/balance", s.balance)
	api("POST /api/maintenance", s.maintenance)

	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		var allowed []string
		for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
			if _, p := mux.Handler(&http.Request{Method: m, URL: r.URL, Host: r.Host}); p != "/api/" && p != "" {
				allowed = append(allowed, m)
			}
		}
		if allowed != nil {
			w.Header().Set("Allow", strings.Join(allowed, ", "))
			refuse(w, http.StatusMethodNotAllowed, "This path doesn't take "+r.Method+". See /apidocs/.")
			return
		}
		refuse(w, http.StatusNotFound, "The API has nothing at this path. See /apidocs/.")
	})
	apidocs(mux)

	return secured(versioned(csrf(mux)))
}

func asset(name string) []byte {
	b, err := assets.ReadFile(name)
	if err != nil {
		panic(err) // it is built in
	}
	return b
}

func etag(b []byte) string {
	h := sha256.Sum256(b)
	const hex = "0123456789abcdef"
	out := []byte{'"'}
	for _, c := range h[:12] {
		out = append(out, hex[c>>4], hex[c&15])
	}
	return string(append(out, '"'))
}

// secured sets the headers every answer has.
func secured(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// Header is what a request that changes something has to carry. Another site
// can't make a browser send it without asking first, which is never allowed.
const Header = "X-SennitFS"

func csrf(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			site := r.Header.Get("Sec-Fetch-Site")
			// A browser doesn't send a token by itself, and with one it is all that counts.
			if r.Header.Get("Authorization") == "" && r.Header.Get(Header) != "1" || site != "" && site != "same-origin" && site != "none" {
				refuse(w, http.StatusForbidden, "Request refused: it didn't come from this page. Programs need an API token.")
				return
			}
		}
		// Only an upload is larger, which is read when it is known who sends it.
		if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/files") {
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		}
		next.ServeHTTP(w, r)
	})
}

type problem struct {
	Error string `json:"error"` // for people
	Code  string `json:"code"`  // for programs
}

// codes are for what has no code of its own.
var codes = map[int]string{
	http.StatusBadRequest: "invalid", http.StatusUnauthorized: "unauthorized", http.StatusForbidden: "denied",
	http.StatusNotFound: "not-found", http.StatusMethodNotAllowed: "not-allowed", http.StatusConflict: "conflict", http.StatusRequestEntityTooLarge: "too-big",
	http.StatusTooManyRequests: "too-many-tries", http.StatusInternalServerError: "internal", http.StatusServiceUnavailable: "unavailable",
}

func refuse(w http.ResponseWriter, status int, text string) {
	reply(w, status, problem{text, codes[status]})
}

func unknownPerson(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		refuse(w, http.StatusUnauthorized, "Sign in first.")
		return
	}
	w.Header().Set("WWW-Authenticate", "Bearer")
	refuse(w, http.StatusUnauthorized, "The API token isn't valid, or its user may not use the API any more.")
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// input reads a request's JSON body.
func input(r *http.Request, v any) error {
	if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t != "application/json" {
		return bad("The request has to be JSON.")
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return &meta.Error{Code: meta.TooBig}
		}
		return bad("The request can't be read: " + err.Error())
	}
	if _, err := d.Token(); err != io.EOF {
		return bad("The request has more than one value.")
	}
	return nil
}

// refusal is an error whose text is shown as it is.
type refusal struct {
	status int
	text   string
}

func (e *refusal) Error() string { return e.text }

func bad(text string) error { return &refusal{http.StatusBadRequest, text} }

var readOnly = &refusal{http.StatusForbidden, "Your account is read only."}

func notFound(text string) error { return &refusal{http.StatusNotFound, text} }

// fail answers with what went wrong.
func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var (
		ref     *refusal
		unknown *client.Unknown
		e       *meta.Error
	)
	status, text := http.StatusInternalServerError, "Something went wrong. See the web UI server's log for details."
	code := ""
	switch {
	case errors.As(err, &ref):
		status, text = ref.status, ref.text
	case errors.As(err, &unknown):
		status, text = http.StatusServiceUnavailable, "The cluster didn't confirm this in time, so it may or may not have been done. Check before trying again."
		code = "unconfirmed"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		status, text = http.StatusServiceUnavailable, "The cluster didn't answer in time."
	case errors.As(err, &e):
		switch e.Code {
		case meta.NoEntry, meta.NoBucket, meta.Stale:
			status = http.StatusNotFound
		case meta.Exists, meta.NotEmpty, meta.Changed, meta.Locked:
			status = http.StatusConflict
		case meta.Invalid, meta.NotDir, meta.IsDir:
			status = http.StatusBadRequest
		case meta.Denied, meta.ReadOnly, meta.Retained:
			status = http.StatusForbidden
		case meta.Quota, meta.Full:
			status = http.StatusInsufficientStorage
		case meta.TooBig:
			status = http.StatusRequestEntityTooLarge
		case meta.NotActive, meta.Unavailable, meta.NoSession:
			status = http.StatusServiceUnavailable
		}
		switch {
		case e.Code == meta.Unavailable || e.Code == meta.NotActive:
			// The client wraps what the cluster said, which names the code too.
			why := e.Text
			for {
				rest, ok := strings.CutPrefix(why, string(e.Code)+": ")
				if !ok {
					break
				}
				why = rest
			}
			text = "The cluster can't do that now."
			if why != "" {
				text = "The cluster says: " + why + "."
			}
		case status != http.StatusInternalServerError:
			text, code = e.Error(), string(e.Code)
		}
	}
	if status >= 500 {
		s.log.Warn("ui request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	if code == "" {
		code = codes[status]
	}
	reply(w, status, problem{text, code})
}
