package wire

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
)

func partKey(t *testing.T, k ClusterKey, name string, roles ...Role) *PartKey {
	t.Helper()
	return ringKey(t, Ring{k}, name, roles...)
}

func ringKey(t *testing.T, k Ring, name string, roles ...Role) *PartKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	made, err := k.Sign(pub, name, roles)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPartKey(priv, &made)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// open is a server that answers anything with who asks, and its address.
func open(t *testing.T, p *PartKey, door *Door) string {
	t.Helper()
	conf, _, err := p.TLS()
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { Answer(w, []byte(Who(r.Context()).String())) }), conf, door, quietLog)
	t.Cleanup(func() { s.Close() })
	return l.Addr().String()
}

func calling(t *testing.T, p *PartKey) *Caller {
	t.Helper()
	_, conf, err := p.TLS()
	if err != nil {
		t.Fatal(err)
	}
	c := NewCaller(conf)
	t.Cleanup(c.Close)
	return c
}

// both asks over both protocols, and fails if they don't say the same.
func both(t *testing.T, c *Caller, method, addr, path string) (string, error) {
	t.Helper()
	b, err := c.Bytes(t.Context(), method, addr, path, nil)
	r, err2 := c.Do(t.Context(), method, addr, path, nil)
	if err2 == nil {
		b2, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if string(b2) != string(b) {
			t.Errorf("%s %s: %q by frames, %q over HTTP", method, path, b, b2)
		}
	}
	if (err == nil) != (err2 == nil) {
		t.Errorf("%s %s: %v by frames, %v over HTTP", method, path, err, err2)
	}
	return string(b), err
}

func TestKeyFile(t *testing.T) {
	k := NewClusterKey()
	p := partKey(t, k, "gate-1", RoleS3, RoleNFS)
	b, err := p.File()
	if err != nil {
		t.Fatal(err)
	}
	q, err := ParsePartKey(b)
	if err != nil || q.ID != p.ID || q.ID == "" || q.Name != "gate-1" || !slices.Equal(q.Roles, p.Roles) {
		t.Fatalf("%+v, %v", q, err)
	}
	if strings.Contains(string(b), k.String()) {
		t.Error("the cluster key is in it")
	}
	line := p.Token()
	if q, err := ParsePartKey([]byte(line + "\n")); err != nil || q.ID != p.ID || !slices.Equal(q.Roles, p.Roles) || strings.ContainsAny(line, " \n") {
		t.Fatalf("%q: %+v, %v", line, q, err)
	}
	for _, n := range []int{len(tokenStart), len(tokenStart) + 50, len(line) - 1, len(line) - 40} {
		if _, err := ParsePartKey([]byte(line[:n])); err == nil {
			t.Errorf("%d characters of a token were taken for all", n)
		}
	}
	other, _ := partKey(t, k, "gate-1", RoleS3, RoleNFS).File()
	cut := func(b []byte) (key, rest string) {
		n := strings.Index(string(b), "-----BEGIN CERT")
		return string(b[:n]), string(b[n:])
	}
	mine, _ := cut(b)
	_, theirs := cut(other)
	for what, s := range map[string]string{"nothing": "", "a cluster key": k.String(), "no certificate": mine, "another's certificate": mine + theirs, "words": "hello"} {
		if _, err := ParsePartKey([]byte(s)); err == nil {
			t.Errorf("%s was taken for a key", what)
		}
	}
	for _, x := range []struct {
		name  string
		roles []Role
	}{{"", []Role{RoleS3}}, {"a b", []Role{RoleS3}}, {"a", nil}, {"a", []Role{"root"}}, {"a", []Role{roleCluster}}, {"a", []Role{RoleS3, RoleS3}}} {
		if _, _, err := k.Sign(p.priv.Public().(ed25519.PublicKey), x.name, x.roles); err == nil {
			t.Errorf("signed %+v", x)
		}
	}
}

func TestIdentity(t *testing.T) {
	k := NewClusterKey()
	root, err := k.Part()
	if err != nil {
		t.Fatal(err)
	}
	all := &Door{Masters: func(*Identity) error { return nil }, Chunks: func(*Identity) error { return nil }}
	addr := open(t, root, all)
	mount := partKey(t, k, "laptop", RoleMount)
	if s, err := both(t, calling(t, mount), "POST", addr, "/master/query"); err != nil || !strings.Contains(s, `"laptop" (mount)`) {
		t.Error(s, err)
	}
	if s, err := both(t, calling(t, root), "POST", addr, "/log/append"); err != nil || !strings.Contains(s, "cluster key") {
		t.Error(s, err)
	}

	// Whatever a holder of a mount's key changes of its certificates, it isn't let in.
	foreign := partKey(t, NewClusterKey(), "laptop", RoleMount)
	// showing is the mount's key with other certificates. It does believe the cluster.
	showing := func(certs ...[]byte) *PartKey {
		p := &PartKey{ID: mount.ID, Name: mount.Name, Roles: mount.Roles, priv: mount.priv}
		p.trust.Store(&trust{certs, mount.trust.Load().authorities})
		return p
	}
	good := mount.trust.Load().certs[0]
	self := ClusterKey(mount.priv.Seed())
	pub := mount.priv.Public().(ed25519.PublicKey)
	own, _, err := self.sign(pub, "", []Role{roleCluster})
	if err != nil {
		t.Fatal(err)
	}
	master := root.trust.Load().certs[0]
	for what, p := range map[string]*PartKey{"of another cluster": foreign, "a master's, seen on the network": showing(master), "its own": showing(own), "none": showing(),
		"its own and the good one": showing(own, good), "the good one and its own": showing(good, own), "the good one and a master's": showing(good, master),
		"a master's and the good one": showing(master, good), "too many": showing(good, good, good)} {
		c := calling(t, p)
		if s, err := both(t, c, "POST", addr, "/master/query"); err == nil {
			t.Errorf("let in with a certificate %s, as %s", what, s)
		}
	}

	// Nor is one believed that poses as a master or a chunk server.
	c := calling(t, partKey(t, k, "gate", RoleS3))
	if _, err := both(t, c, "POST", open(t, mount, all), "/master/command"); err == nil {
		t.Error("a mount was taken for a master")
	}
	if _, err := both(t, c, "GET", open(t, mount, all), "/chunk/x"); err == nil {
		t.Error("a mount was taken for a chunk server")
	}
	chunks := open(t, partKey(t, k, "c1", RoleChunks), all)
	if _, err := both(t, c, "GET", chunks, "/chunk/x"); err != nil {
		t.Error(err)
	}
	if _, err := both(t, c, "POST", chunks, "/master/command"); err == nil {
		t.Error("a chunk server was taken for a master")
	}
	if _, err := both(t, c, "GET", chunks, "/"); err == nil {
		t.Error("a chunk server was taken for a master that is there")
	}
}

// A key that isn't good any more is refused on a connection that is open.
func TestDoor(t *testing.T) {
	k := NewClusterKey()
	root, _ := k.Part()
	good := true
	door := &Door{Masters: func(i *Identity) error {
		if good {
			return nil
		}
		return denied("revoked")
	}}
	addr := open(t, root, door)
	c := calling(t, partKey(t, k, "gate", RoleS3))
	if _, err := both(t, c, "POST", addr, "/master/query"); err != nil {
		t.Fatal(err)
	}
	if _, err := both(t, c, "GET", addr, "/chunk/x"); meta.CodeOf(err) != meta.Denied {
		t.Error("without a list of the keys that are good:", err)
	}
	good = false
	if _, err := both(t, c, "POST", addr, "/master/query"); meta.CodeOf(err) != meta.Denied {
		t.Error("with a revoked key:", err)
	}
	if _, err := both(t, calling(t, root), "POST", addr, "/master/query"); err != nil {
		t.Error("with the cluster key:", err)
	}
}

// What each role may ask, written out once more: a change of the rules has to be
// meant.
func TestRules(t *testing.T) {
	may := map[Role]string{
		RoleChunks: "GET / | POST /master/masters | POST /master/renew | POST /master/hello | POST /master/bad | POST /master/journals | GET /chunk/ | PUT /passed/",
		RoleS3:     "GET / | POST /master/masters | POST /master/renew | POST /master/command | POST /master/query | POST /master/watch | POST /master/bad | GET /chunk/ | PUT /chunk/",
	}
	may[RoleNFS], may[RoleMount], may[RoleUI] = may[RoleS3], may[RoleS3], may[RoleS3]
	may[RoleAdmin] = may[RoleS3] + " | POST /master/change | POST /master/ping | POST /master/check | GET /master/copy | POST /master/settle | POST /master/damaged | POST /master/alert-test | GET /copies | PUT /copies/"
	door := &Door{Masters: func(*Identity) error { return nil }, Chunks: func(*Identity) error { return nil }}
	for _, r := range Roles {
		want := strings.Split(may[r], " | ")
		for _, what := range append(slices.Collect(maps.Keys(rules)), "POST /", "GET /master/command", "POST /master/other", "DELETE /chunk/x", "POST /chunks/", "GET /log") {
			method, p, _ := strings.Cut(what, " ")
			if err := door.admit(&Identity{ID: "x", Name: "x", Roles: []Role{r}}, method, p); (err == nil) != slices.Contains(want, what) {
				t.Errorf("%s asks for %s: %v", r, what, err)
			}
		}
	}
	if door.admit(nil, "GET", "/") == nil || door.admit(&Identity{}, "GET", "/") == nil {
		t.Error("somebody without a role is let in")
	}
}

// Another way to write a path mustn't get around the rules.
func TestOddPaths(t *testing.T) {
	k := NewClusterKey()
	root, _ := k.Part()
	addr := open(t, root, &Door{Masters: func(*Identity) error { return nil }, Chunks: func(*Identity) error { return nil }})
	c := calling(t, partKey(t, k, "gate", RoleS3))
	for _, p := range []string{"/chunk/../log/append", "//log/append", "/chunk/%2e%2e/log/append", "/%6cog/append", "/chunk/x/", "/chunk//x", "/chunk/..%2flog/append"} {
		for _, m := range []string{"GET", "POST", "PUT"} {
			if s, err := c.Bytes(t.Context(), m, addr, p, nil); err == nil && p != "/chunk/%2e%2e/log/append" && p != "/chunk/..%2flog/append" {
				t.Errorf("%s %s by frames: %s", m, p, s) // where nothing is decoded those two are odd names of chunks
			}
			if r, err := c.Do(t.Context(), m, addr, p, nil); err == nil {
				r.Body.Close()
				t.Errorf("%s %s over HTTP", m, p)
			}
		}
	}
}

// Every request that is served has a rule, and there are none for others.
func TestAllPathsHaveRules(t *testing.T) {
	handle := regexp.MustCompile(`\bHandle(?:Func)?\(`)
	known := regexp.MustCompile(`\b(?:wire\.)?Handle(Func)?\((?:mux, |in, )?"([^"]+)"`)
	seen := map[string]bool{"GET /": true} // served by nobody, and so answered with an error
	for _, dir := range []string{".", "../master", "../chunkd", "../app"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatal(dir, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for n, line := range strings.Split(string(b), "\n") {
				if !handle.MatchString(line) || strings.Contains(line, `mux.HandleFunc("POST "+path`) || strings.HasPrefix(strings.TrimSpace(line), "//") {
					continue
				}
				m := known.FindStringSubmatch(line)
				if m == nil {
					t.Errorf("%s:%d: what is served here can't be told: %s", f, n+1, line)
					continue
				}
				method, p, ok := strings.Cut(m[2], " ")
				if !ok {
					if method, p = "POST", m[2]; m[1] != "" || strings.HasSuffix(p, "/") {
						continue // all below it goes to another mux, whose paths are here too
					}
				}
				if _, ok := ruleOf(method, p); !ok {
					t.Errorf("%s:%d: no rule for %s %s", f, n+1, method, p)
				}
				for _, x := range []string{"/log/", "/chunk/", "/passed/", "/copies/"} {
					if strings.HasPrefix(p, x) {
						p = x
					}
				}
				seen[method+" "+p] = true
			}
		}
	}
	for r := range rules {
		if !seen[r] {
			t.Errorf("there is a rule for %s, which nobody serves", r)
		}
	}
}

func TestVersionComesFirst(t *testing.T) {
	// One of another cluster and version hears about the version.
	a, _ := NewClusterKey().Part()
	conf, _, err := a.tls("99.0.0")
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := Serve(l, http.NewServeMux(), conf, nil, quietLog)
	defer s.Close()
	c := calling(t, partKey(t, NewClusterKey(), "x", RoleMount))
	if _, err := c.Bytes(t.Context(), "POST", l.Addr().String(), "/master/query", nil); !errors.Is(err, version.ErrOther) {
		t.Error(err)
	}
}
