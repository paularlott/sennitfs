package wire

import (
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
)

// service is the part that answers a request.
type service int

const (
	either service = iota
	masters
	chunkServers
)

// rule says which part answers a request, and which keys may ask for it. Who
// holds the cluster key may ask for anything.
type rule struct {
	by  service
	may []Role
}

var (
	gateways = []Role{RoleS3, RoleNFS, RoleMount, RoleUI, RoleAdmin}
	anyRole  = Roles
	onlyThey []Role // the masters among themselves, and what they ask of chunk servers
)

// rules has every request there is. What isn't here is refused. For /log/,
// /chunk/, /passed/ and /copies/ it is whatever follows. What may be in a command or a
// query is said by package meta.
var rules = map[string]rule{
	"GET /": {either, anyRole}, // nothing: it only shows that somebody answers

	"POST /log/": {masters, onlyThey},
	"GET /log/":  {masters, onlyThey},

	"POST /master/masters":  {masters, anyRole},
	"POST /master/change":   {masters, []Role{RoleAdmin}},
	"POST /master/command":  {masters, gateways},
	"POST /master/query":    {masters, gateways},
	"POST /master/watch":    {masters, gateways},
	"POST /master/takeover": {masters, onlyThey},
	"POST /master/ping":     {masters, []Role{RoleAdmin}},
	"POST /master/renew":    {masters, anyRole},

	"POST /master/alerts":     {masters, onlyThey},
	"POST /master/alert-test": {masters, []Role{RoleAdmin}},

	"POST /master/check":    {masters, []Role{RoleAdmin}},
	"GET /master/copy":      {masters, []Role{RoleAdmin}},
	"POST /master/settle":   {masters, []Role{RoleAdmin}},
	"POST /master/damaged":  {masters, []Role{RoleAdmin}},
	"POST /master/hello":    {masters, []Role{RoleChunks}},
	"POST /master/journals": {masters, []Role{RoleChunks}},
	"POST /master/bad":      {masters, append([]Role{RoleChunks}, gateways...)},

	// Knowing a chunk's hash is the right to read it: see docs/design.md.
	"GET /chunk/": {chunkServers, append([]Role{RoleChunks}, gateways...)},
	"PUT /chunk/": {chunkServers, gateways},
	// What one of those stored on a chunk server, which passes it on to the next.
	"PUT /passed/": {chunkServers, []Role{RoleChunks}},

	"POST /chunks/list":   {chunkServers, onlyThey},
	"POST /chunks/verify": {chunkServers, onlyThey},
	"POST /chunks/delete": {chunkServers, onlyThey},
	"POST /chunks/pull":   {chunkServers, onlyThey},
	"POST /journals":      {chunkServers, onlyThey},

	// Copies of the metadata. Reading one is for a rescue, which needs the
	// cluster key anyway.
	"GET /copies":  {chunkServers, []Role{RoleAdmin}},
	"PUT /copies/": {chunkServers, []Role{RoleAdmin}},
	"GET /copies/": {chunkServers, onlyThey},
}

// ruleOf finds the rule for a request.
func ruleOf(method, p string) (rule, bool) {
	for _, x := range []string{"/log/", "/chunk/", "/passed/", "/copies/"} {
		if strings.HasPrefix(p, x) {
			p = x
			break
		}
	}
	r, ok := rules[method+" "+p]
	return r, ok
}

// Door says which keys are still good. A key's certificate lasts for ever, so
// it has to be asked for each request. A nil function lets in nobody but who
// holds the cluster key.
type Door struct {
	Masters func(*Identity) error // for what this process answers as a master
	Chunks  func(*Identity) error // and as a chunk server
	Key     *PartKey              // this process's, for whom it believes now
}

func denied(text string) error { return &meta.Error{Code: meta.Denied, Text: text} }

func (d *Door) admit(i *Identity, method, p string) error {
	if i == nil {
		return denied("who are you?")
	}
	if d != nil && d.Key != nil && !d.Key.believes(i) {
		return denied(i.String() + " is from before the cluster key was changed")
	}
	if i.Cluster {
		return nil
	}
	r, ok := ruleOf(method, p)
	if !ok || !slices.ContainsFunc(i.Roles, func(x Role) bool { return slices.Contains(r.may, x) }) {
		return denied(i.String() + " may not ask for " + method + " " + p)
	}
	good := func(fn func(*Identity) error) error {
		if fn == nil {
			return denied("only a holder of the cluster key can ask for that here")
		}
		return fn(i)
	}
	if d == nil {
		d = &Door{}
	}
	switch r.by {
	case masters:
		return good(d.Masters)
	case chunkServers:
		return good(d.Chunks)
	}
	return nil
}

// guard is in front of all that is served.
func guard(h http.Handler, d *Door) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := Who(r.Context())
		if i == nil { // over HTTP
			i = peerOf(r.TLS)
			r = r.WithContext(As(r.Context(), i))
		}
		// What is asked for has to be what the rule was found for.
		if r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path {
			Fail(w, denied("that isn't a path"))
			return
		}
		if err := d.admit(i, r.Method, r.URL.Path); err != nil {
			Fail(w, err)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// serves says whether somebody can be believed as the one who answers a request.
func (i *Identity) serves(method, p string) bool {
	if i == nil {
		return false
	}
	r, ok := ruleOf(method, p)
	return i.Cluster || ok && r.by == chunkServers && i.Is(RoleChunks)
}
