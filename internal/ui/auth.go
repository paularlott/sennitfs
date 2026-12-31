package ui

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

const (
	cookie    = "sennit_ui"
	loginLast = 12 * time.Hour

	// Failed logins allowed in a window, from one address and from all.
	failWindow = time.Minute
	failsOne   = 5
	failsAll   = 50
)

// auth is who is signed in. A login is a signed cookie, so nothing about it is
// kept here except which ones were signed out, until they would have run out.
type auth struct {
	key []byte
	now func() time.Time

	mu    sync.Mutex
	fails map[string][]time.Time // by address
	all   []time.Time
	out   map[string]time.Time // signed out, by cookie value, with its end
}

func newAuth(key []byte) *auth {
	return &auth{key: key, now: time.Now,
		fails: map[string][]time.Time{}, out: map[string]time.Time{}}
}

func (a *auth) sign(b []byte) []byte {
	h := hmac.New(sha256.New, a.key)
	h.Write(b)
	return h.Sum(nil)
}

// login is what a cookie says.
type login struct {
	until time.Time
	key   string // the user's access key, "" for the account in the configuration
	since int64  // when that user's password was set
}

const loginSize = 32 // without the access key and the signature

// token is the end of a login, a random number so that each is different, whose
// it is, and a signature of all that.
func (a *auth) token(l login) string {
	b := make([]byte, loginSize)
	binary.BigEndian.PutUint64(b, uint64(l.until.Unix()))
	binary.BigEndian.PutUint64(b[8:], uint64(l.since))
	rand.Read(b[16:])
	b = append(b, l.key...)
	return base64.RawURLEncoding.EncodeToString(append(b, a.sign(b)...))
}

// valid reads a token, if it is good now.
func (a *auth) valid(token string) (l login, ok bool) {
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	n := len(b) - sha256.Size
	if err != nil || n < loginSize || !hmac.Equal(b[n:], a.sign(b[:n])) {
		return login{}, false
	}
	l = login{time.Unix(int64(binary.BigEndian.Uint64(b)), 0), string(b[loginSize:n]), int64(binary.BigEndian.Uint64(b[8:]))}
	if !a.now().Before(l.until) {
		return login{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, out := a.out[token]
	return l, !out
}

// person is who asks, with what they may do now.
type person struct {
	name  string
	write bool
	user  *meta.User // nil for the account in the configuration
}

// opens says whether they may see what is in a bucket's files. Who may change
// anything here could give themselves any right, so has all.
func (p *person) opens(bucket string) bool { return p.write || p.user.May(bucket, false) }

// who is whom files take them for, nil for the account in the configuration. Who
// may only look isn't root to files, admin over S3 or not.
func (p *person) who() *meta.Who {
	if p.user == nil {
		return nil
	}
	w := p.user.Who()
	w.All = p.write
	return w
}

type personKey struct{}

func whoAsks(r *http.Request) *person { return r.Context().Value(personKey{}).(*person) }

// who returns the person that a request comes from, nil for nobody. What they may
// do is looked up each time, as it can have changed since they signed in.
func (s *server) who(r *http.Request) (*person, error) {
	for _, c := range r.CookiesNamed(cookie) {
		l, ok := s.auth.valid(c.Value)
		if !ok {
			continue
		}
		if l.key == "" {
			return &person{name: s.name, write: true}, nil
		}
		// With the cluster not answering one can go on looking at what is known here.
		us, err := s.known.get(r, s.c)
		if err != nil {
			return nil, err
		}
		for _, u := range us {
			if u.Key == l.key && u.UI != "" && u.Since == l.since {
				return &person{u.Name, u.UI == meta.UIWrite, u}, nil
			}
		}
	}
	return nil, nil
}

// known has the users for a moment, so that not every request asks for them.
type known struct {
	mu   sync.Mutex
	at   time.Time
	list []*meta.User
}

const knownFor = 2 * time.Second

func (k *known) get(r *http.Request, c *client.Client) ([]*meta.User, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.list != nil && time.Since(k.at) < knownFor {
		return k.list, nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusWait)
	defer cancel()
	l, err := c.Users(ctx)
	switch {
	case err == nil:
		k.list, k.at = append([]*meta.User{}, l...), time.Now()
	case k.list == nil || r.Method != http.MethodGet:
		return nil, err
	default:
		k.at = time.Now() // so that not every request waits for an answer
	}
	return k.list, nil
}

func (k *known) forget() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.at = time.Time{}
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

// try has a password checked. retry is set instead when there were too many wrong
// ones: how long to wait. Until the check says otherwise it counts as wrong, so
// that many at once get no further than many in a row.
func (a *auth) try(from string, check func() (bool, error)) (ok bool, retry time.Duration, err error) {
	at, retry := a.attempt(from)
	if retry > 0 {
		return false, retry, nil
	}
	if ok, err = check(); !ok && err == nil {
		return false, 0, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if n := slices.Index(a.all, at); n >= 0 {
		a.all = slices.Delete(a.all, n, n+1)
	}
	if ok {
		delete(a.fails, from)
	} else if n := slices.Index(a.fails[from], at); n >= 0 {
		a.fails[from] = slices.Delete(a.fails[from], n, n+1)
	}
	return ok, 0, err
}

func (a *auth) attempt(from string) (now time.Time, retry time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now = a.now()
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
		return now, failWindow - now.Sub(l[0])
	}
	if len(a.all) >= failsAll {
		return now, failWindow - now.Sub(a.all[0])
	}
	a.fails[from] = append(a.fails[from], now)
	a.all = append(a.all, now)
	return now, 0
}

func setCookie(w http.ResponseWriter, r *http.Request, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: cookie, Value: value, Path: "/", MaxAge: age,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		// A proxy in front may be the end of the TLS.
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
}

type session struct {
	Authenticated bool   `json:"authenticated"`
	Name          string `json:"name"`
	Write         bool   `json:"write"`
	// Empty says that nobody can sign in yet.
	Empty bool `json:"empty"`
}

func (s *server) getSession(w http.ResponseWriter, r *http.Request) {
	p, err := s.who(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if p != nil {
		reply(w, http.StatusOK, session{Authenticated: true, Name: p.name, Write: p.write})
		return
	}
	empty := false
	if s.password == nil {
		l, err := s.known.get(r, s.c)
		empty = err == nil && !slices.ContainsFunc(l, func(u *meta.User) bool { return u.UI != "" })
	}
	reply(w, http.StatusOK, session{Empty: empty})
}

// check returns the login for a name and password, nil if they are wrong.
func (s *server) check(r *http.Request, name, password string) (*login, *person, error) {
	until := s.auth.now().Add(loginLast)
	given := sha256.Sum256([]byte(password))
	// The account in the configuration works also when no master does.
	if name == s.name && s.password != nil && subtle.ConstantTimeCompare(given[:], s.password[:]) == 1 {
		return &login{until: until}, &person{name: name, write: true}, nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	u, err := s.c.Login(ctx, name, password)
	if meta.CodeOf(err) == meta.Denied {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	s.known.forget()
	return &login{until, u.Key, u.Since}, &person{u.Name, u.UI == meta.UIWrite, u}, nil
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if err := input(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	var l *login
	var p *person
	ok, retry, err := s.auth.try(address(r), func() (_ bool, err error) {
		l, p, err = s.check(r, strings.TrimSpace(in.Name), in.Password)
		return l != nil, err
	})
	switch {
	case err != nil:
		s.fail(w, r, err)
	case retry > 0:
		secs := int(retry/time.Second) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		reply(w, http.StatusTooManyRequests, problem{"Too many wrong passwords. Try again in " + strconv.Itoa(secs) + " s."})
	case !ok:
		s.log.Warn("ui login failed", "from", r.RemoteAddr)
		reply(w, http.StatusUnauthorized, problem{"Wrong user name or password."})
	default:
		setCookie(w, r, s.auth.token(*l), int(loginLast/time.Second))
		s.log.Info("ui login", "user", p.name, "from", r.RemoteAddr)
		reply(w, http.StatusOK, session{Authenticated: true, Name: p.name, Write: p.write})
	}
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	a := s.auth
	for _, c := range r.CookiesNamed(cookie) {
		if l, ok := a.valid(c.Value); ok {
			a.mu.Lock()
			for k, end := range a.out {
				if !a.now().Before(end) {
					delete(a.out, k)
				}
			}
			a.out[c.Value] = l.until
			a.mu.Unlock()
		}
	}
	setCookie(w, r, "", -1)
	reply(w, http.StatusOK, session{})
}
