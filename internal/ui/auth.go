package ui

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

const (
	cookie    = "sennit_ui"
	loginLast = 12 * time.Hour

	// Failed logins allowed in a window, from one address and from all.
	failWindow = time.Minute
	failsOne   = 5
	failsAll   = 50
)

// auth is who may get in. A login is a signed cookie, so nothing about it is
// kept here except which ones were signed out, until they would have run out.
type auth struct {
	password [32]byte
	key      []byte
	now      func() time.Time

	mu    sync.Mutex
	fails map[string][]time.Time // by address
	all   []time.Time
	out   map[string]time.Time // signed out, by cookie value, with its end
}

func newAuth(password string, key []byte) *auth {
	return &auth{password: sha256.Sum256([]byte(password)), key: key, now: time.Now,
		fails: map[string][]time.Time{}, out: map[string]time.Time{}}
}

func (a *auth) sign(b []byte) []byte {
	h := hmac.New(sha256.New, a.key)
	h.Write(b)
	return h.Sum(nil)
}

// token is the end of a login, a random number so that each is different, and
// a signature of both.
func (a *auth) token(until time.Time) string {
	b := make([]byte, 24)
	binary.BigEndian.PutUint64(b, uint64(until.Unix()))
	rand.Read(b[8:])
	return base64.RawURLEncoding.EncodeToString(append(b, a.sign(b)...))
}

// valid returns when a token runs out, if it is good now.
func (a *auth) valid(token string) (time.Time, bool) {
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(b) != 24+sha256.Size || !hmac.Equal(b[24:], a.sign(b[:24])) {
		return time.Time{}, false
	}
	until := time.Unix(int64(binary.BigEndian.Uint64(b)), 0)
	if !a.now().Before(until) {
		return time.Time{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, out := a.out[token]
	return until, !out
}

func (a *auth) loggedIn(r *http.Request) bool {
	for _, c := range r.CookiesNamed(cookie) {
		if _, ok := a.valid(c.Value); ok {
			return true
		}
	}
	return false
}

func address(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// One machine has a whole /64 of IPv6 to try from.
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() && !ip.Is4In6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.String()
		}
	}
	return host
}

// try checks a password. retry is set instead when there were too many wrong
// ones: how long to wait.
func (a *auth) try(from, password string) (ok bool, retry time.Duration) {
	given := sha256.Sum256([]byte(password))
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	old := func(l []time.Time) []time.Time {
		for len(l) > 0 && now.Sub(l[0]) >= failWindow {
			l = l[1:]
		}
		return l
	}
	a.all = old(a.all)
	for k, l := range a.fails {
		if l = old(l); len(l) == 0 {
			delete(a.fails, k)
		} else {
			a.fails[k] = l
		}
	}
	if l := a.fails[from]; len(l) >= failsOne {
		return false, failWindow - now.Sub(l[0])
	}
	if len(a.all) >= failsAll {
		return false, failWindow - now.Sub(a.all[0])
	}
	if subtle.ConstantTimeCompare(given[:], a.password[:]) != 1 {
		a.fails[from] = append(a.fails[from], now)
		a.all = append(a.all, now)
		return false, 0
	}
	delete(a.fails, from)
	return true, 0
}

func setCookie(w http.ResponseWriter, r *http.Request, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: cookie, Value: value, Path: "/", MaxAge: age,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		// A proxy in front may be the end of the TLS.
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
}

func (s *server) getSession(w http.ResponseWriter, r *http.Request) {
	reply(w, http.StatusOK, map[string]bool{"authenticated": s.auth.loggedIn(r)})
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	if err := input(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	ok, retry := s.auth.try(address(r), in.Password)
	switch {
	case retry > 0:
		secs := int(retry/time.Second) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		reply(w, http.StatusTooManyRequests, problem{"Too many wrong passwords. Try again in " + strconv.Itoa(secs) + " s."})
	case !ok:
		s.log.Warn("ui login failed", "from", r.RemoteAddr)
		reply(w, http.StatusUnauthorized, problem{"Wrong password."})
	default:
		setCookie(w, r, s.auth.token(s.auth.now().Add(loginLast)), int(loginLast/time.Second))
		reply(w, http.StatusOK, map[string]bool{"authenticated": true})
	}
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	a := s.auth
	for _, c := range r.CookiesNamed(cookie) {
		if until, ok := a.valid(c.Value); ok {
			a.mu.Lock()
			for k, end := range a.out {
				if !a.now().Before(end) {
					delete(a.out, k)
				}
			}
			a.out[c.Value] = until
			a.mu.Unlock()
		}
	}
	setCookie(w, r, "", -1)
	reply(w, http.StatusOK, map[string]bool{"authenticated": false})
}
