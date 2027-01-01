package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/paularlott/sennitfs/internal/meta"
)

// with sends a request as a program does: with a token, and nothing that the page
// sends.
func (r *rig) with(token, method, target, body string, change ...func(*http.Request)) *httptest.ResponseRecorder {
	r.t.Helper()
	return r.send(method, target, body, append([]func(*http.Request){func(q *http.Request) {
		q.Header.Del(Header)
		q.Header.Set("Authorization", "Bearer "+token)
	}}, change...)...)
}

func (r *rig) apiToken(user string) string {
	r.t.Helper()
	var made struct{ APIToken string }
	r.ok("POST", "/api/users/"+user+"/api-token", "", &made)
	if len(made.APIToken) < 40 || !strings.HasPrefix(made.APIToken, "sennit_") {
		r.t.Fatalf("token %q", made.APIToken)
	}
	return made.APIToken
}

func TestAPITokens(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"photos","copies":1}`, nil)
	r.refused(400, "POST", "/api/users", `{"name":"x","api":true}`) // which has nothing to use it for
	var made map[string]string
	r.ok("POST", "/api/users", `{"name":"tool","ui":"write","api":true}`, &made)
	tool := made["key"]
	r.ok("POST", "/api/users", `{"name":"eyes","ui":"read","api":true}`, &made)
	eyes := made["key"]
	r.ok("POST", "/api/users", `{"name":"none","ui":"write"}`, &made)
	none := made["key"]
	r.refused(400, "POST", "/api/users/"+none+"/api-token", "")

	a, b := r.apiToken(tool), r.apiToken(eyes)
	admin := r.cookie
	r.cookie = nil
	code := func(want int, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != want {
			t.Errorf("%d %s, want %d", w.Code, w.Body, want)
		}
	}
	code(200, r.with(a, "GET", "/api/buckets/photos", ""))
	code(201, r.with(a, "POST", "/api/buckets", `{"name":"music"}`))
	code(200, r.with(a, "GET", "/api/users", ""))
	code(200, r.with(b, "GET", "/api/overview", ""))
	code(403, r.with(b, "GET", "/api/users", ""))
	code(403, r.with(b, "POST", "/api/buckets", `{"name":"other"}`))
	code(403, r.with(a, "POST", "/api/password", `{"was":"x","password":"yyyyyyyyyyyy"}`))
	w := r.with("sennit_wrong", "GET", "/api/overview", "")
	if code(401, w); w.Header().Get("WWW-Authenticate") != "Bearer" || !strings.Contains(w.Body.String(), `"unauthorized"`) {
		t.Error(w.Header(), w.Body)
	}
	code(401, r.with("", "GET", "/api/overview", ""))
	// A browser that is signed in can't be made to act for another by a wrong token.
	r.cookie = admin
	code(401, r.with("sennit_wrong", "GET", "/api/overview", ""))
	code(403, r.with(a, "POST", "/api/maintenance", `{"on":true}`, func(q *http.Request) { q.Header.Set("Sec-Fetch-Site", "cross-site") }))

	// Nothing that is read has the token or its hash.
	l := r.send("GET", "/api/users", "").Body.String()
	if strings.Contains(l, a) || strings.Count(l, `"apiToken":true`) != 2 || strings.Contains(r.log.String(), a) {
		t.Error("the list, or the log:", l)
	}

	// Other changes leave the token as it is, another one replaces it.
	r.ok("PATCH", "/api/users/"+tool, `{"name":"tools"}`, nil)
	var u user
	if r.ok("GET", "/api/users/"+tool, "", &u); u.Name != "tools" || u.UI != "write" || !u.API || !u.HasAPI {
		t.Errorf("%+v", u)
	}
	code(200, r.with(a, "GET", "/api/users", ""))
	c := r.apiToken(tool)
	code(401, r.with(a, "GET", "/api/users", ""))
	code(200, r.with(c, "GET", "/api/users", ""))
	// It ends with the right to use it, and doesn't come back with that.
	r.ok("PATCH", "/api/users/"+tool, `{"api":false}`, nil)
	code(401, r.with(c, "GET", "/api/users", ""))
	r.ok("PATCH", "/api/users/"+tool, `{"api":true}`, nil)
	code(401, r.with(c, "GET", "/api/users", ""))
	r.refused(400, "PATCH", "/api/users/"+eyes, `{"ui":""}`)
	r.ok("PATCH", "/api/users/"+eyes, `{"ui":"","api":false}`, nil)
	code(401, r.with(b, "GET", "/api/overview", ""))
}

func TestAPIVersions(t *testing.T) {
	r := newRig(t).login()
	for _, x := range []struct {
		ask, get string
		status   int
	}{{"", apiVersions[0], 200}, {apiVersions[0], apiVersions[0], 200}, {"1999-01-01", apiVersions[len(apiVersions)-1], 400}} {
		w := r.send("GET", "/api/buckets", "", func(q *http.Request) {
			if x.ask != "" {
				q.Header.Set(VersionHeader, x.ask)
			}
		})
		if w.Code != x.status || w.Header().Get(VersionHeader) != x.get {
			t.Errorf("%q: %d %s %s", x.ask, w.Code, w.Header().Get(VersionHeader), w.Body)
		}
	}
	if w := r.send("GET", "/api/nothing", ""); w.Code != 404 || !strings.Contains(w.Body.String(), `"not-found"`) {
		t.Error(w.Code, w.Body)
	}
}

// What a change doesn't name stays.
func TestPartOfABucket(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"photos","copies":3,"writeCopies":1,"quota":5000,"posix":true}`, nil)
	var b bucket
	r.ok("PATCH", "/api/buckets/photos", `{"quota":9000}`, &b)
	if b.Copies != 3 || b.Writes != 1 || b.Quota != 9000 || !b.Posix {
		t.Errorf("%+v", b)
	}
	r.ok("PATCH", "/api/buckets/photos", `{"copies":2}`, &b)
	if b.Copies != 2 || b.Writes != 1 || b.Quota != 9000 {
		t.Errorf("%+v", b)
	}
}

func TestPolicyAndForget(t *testing.T) {
	r := newRig(t).login()
	r.ok("POST", "/api/buckets", `{"name":"photos","copies":1}`, nil)
	r.refused(404, "GET", "/api/buckets/photos/policy", "")
	r.refused(400, "PUT", "/api/buckets/photos/policy", `{"nonsense":1}`)
	r.refused(400, "PUT", "/api/buckets/photos/policy", "")
	const text = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::photos/*"}]}`
	r.ok("PUT", "/api/buckets/photos/policy", text, nil)
	if got := strings.TrimSpace(r.send("GET", "/api/buckets/photos/policy", "").Body.String()); got != text {
		t.Error(got)
	}
	r.ok("DELETE", "/api/buckets/photos/policy", "", nil)
	r.refused(404, "GET", "/api/buckets/photos/policy", "")
	r.refused(404, "GET", "/api/buckets/none", "")
	r.refused(404, "GET", "/api/users/none", "")
}

func TestDocsPages(t *testing.T) {
	r := newRig(t) // nobody is signed in
	for target, kind := range map[string]string{"/apidocs/": "text/html", "/apidocs/apidocs.js": "text/javascript", "/apidocs/apidocs.css": "text/css", "/apidocs/redoc.js": "text/javascript", "/apidocs/openapi.yaml": "application/yaml"} {
		w := r.send("GET", target, "")
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), kind) || w.Body.Len() == 0 {
			t.Errorf("%s: %d %v", target, w.Code, w.Header())
		}
		if p := w.Header().Get("Content-Security-Policy"); !strings.Contains(p, "default-src 'none'") || strings.Contains(p, "http") {
			t.Errorf("%s: policy %q", target, p)
		}
	}
	plain := r.send("GET", "/apidocs/redoc.js", "")
	packed := r.send("GET", "/apidocs/redoc.js", "", func(q *http.Request) { q.Header.Set("Accept-Encoding", "gzip, br") })
	if plain.Header().Get("Content-Encoding") != "" || packed.Header().Get("Content-Encoding") != "gzip" || packed.Body.Len() >= plain.Body.Len()/2 {
		t.Error(plain.Header(), plain.Body.Len(), packed.Header(), packed.Body.Len())
	}
	if m := regexp.MustCompile(`cdn\.redoc[a-z.]*|otel\.cloud[a-z.]*`).FindString(plain.Body.String()); m != "" {
		t.Errorf("Redoc would ask %s", m)
	}
	if w := r.send("GET", "/apidocs", ""); w.Code != 301 || w.Header().Get("Location") != "/apidocs/" {
		t.Error(w.Code, w.Header())
	}
}

type described struct {
	Info  struct{ Version string }
	Paths map[string]map[string]struct {
		OperationID string `yaml:"operationId"`
		Summary     string
		Tags        []string
	}
	Tags       []struct{ Name string }
	Components struct {
		Schemas map[string]struct {
			Properties map[string]map[string]any
			Required   []string
		}
	}
}

// The description has what the server has, and nothing else.
func TestDescription(t *testing.T) {
	text := asset("assets/apidocs/openapi.yaml")
	var d described
	if err := yaml.Unmarshal(text, &d); err != nil {
		t.Fatal(err)
	}
	if v := apiVersions[len(apiVersions)-1]; d.Info.Version != v {
		t.Errorf("it is of version %s, not %s", d.Info.Version, v)
	}

	// Signing in with a password is for the page.
	pages := []string{"POST /api/login", "POST /api/logout", "POST /api/password"}
	src, err := os.ReadFile("ui.go")
	if err != nil {
		t.Fatal(err)
	}
	var have, told, ids []string
	for _, m := range regexp.MustCompile(`(?:api|mux\.HandleFunc)\("([A-Z]+ /api/[^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		if !slices.Contains(pages, m[1]) {
			have = append(have, m[1])
		}
	}
	for path, l := range d.Paths {
		for method, o := range l {
			told, ids = append(told, strings.ToUpper(method)+" "+path), append(ids, o.OperationID)
			if o.OperationID == "" || o.Summary == "" || len(o.Tags) != 1 || !slices.ContainsFunc(d.Tags, func(x struct{ Name string }) bool { return x.Name == o.Tags[0] }) {
				t.Errorf("%s %s: %+v", method, path, o)
			}
		}
	}
	slices.Sort(have)
	slices.Sort(told)
	if !slices.Equal(have, told) || len(have) < 30 {
		t.Errorf("the server has\n%s\nand described are\n%s", strings.Join(have, "\n"), strings.Join(told, "\n"))
	}
	slices.Sort(ids)
	if n := len(ids); len(slices.Compact(ids)) != n {
		t.Error("an operationId is used twice")
	}

	for name, v := range map[string]any{
		"Error": problem{}, "Session": session{}, "Overview": overview{}, "Alert": alert{}, "Master": master{}, "ChunkServer": chunkServer{}, "Disk": disk{},
		"Repair": repair{}, "Balance": balance{}, "DrainState": drain{}, "Member": member{}, "History": past{}, "Bucket": bucket{}, "Archive": archive{}, "ObjectLock": lock{},
		"LifecycleRule": lifeRule{}, "Folder": folder{}, "Crumb": crumb{}, "Entry": entry{}, "Schedule": schedule{}, "SnapshotRule": snapRule{}, "Snapshot": snapshot{},
		"Grant": meta.Grant{}, "User": user{}, "NewUser": userInput{}, "UserChange": userInput{},
	} {
		var l []string
		for k, p := range d.Components.Schemas[name].Properties {
			if l = append(l, k); p["description"] == nil {
				t.Errorf("%s.%s isn't explained", name, k)
			}
		}
		slices.Sort(l)
		if want := fields(reflect.TypeOf(v)); !slices.Equal(l, want) {
			t.Errorf("%s has\n%v\nand described are\n%v", name, want, l)
		}
	}
	used := map[string]bool{}
	for _, m := range regexp.MustCompile(`#/components/schemas/(\w+)`).FindAllStringSubmatch(string(text), -1) {
		if used[m[1]] = true; d.Components.Schemas[m[1]].Properties == nil && m[1] != "Done" {
			t.Errorf("there is no schema %s", m[1])
		}
	}
	for name := range d.Components.Schemas {
		if !used[name] {
			t.Errorf("nothing uses the schema %s", name)
		}
	}
}

// fields are the names that a struct has in JSON.
func fields(t reflect.Type) (l []string) {
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Anonymous && name == "" {
			l = append(l, fields(f.Type)...)
		} else if name != "-" && name != "" {
			l = append(l, name)
		}
	}
	slices.Sort(l)
	return l
}
