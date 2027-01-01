package s3

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

const versioningOn, versioningOff = "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>", "<VersioningConfiguration><Status>Suspended</Status></VersioningConfiguration>"

type listedVersion struct {
	Key, VersionId, ETag string
	IsLatest             bool
	Size                 int
}

type listedVersions struct {
	Version, DeleteMarker              []listedVersion
	IsTruncated                        bool
	NextKeyMarker, NextVersionIdMarker string
	Prefixes                           []string `xml:"CommonPrefixes>Prefix"`
}

// versions lists all, in pages of a size.
func (u *user) versions(bucket, query string, page int) (out listedVersions) {
	u.t.Helper()
	marker := ""
	for {
		var l listedVersions
		if err := xml.Unmarshal(u.want(200, "GET", fmt.Sprintf("/%s?versions&max-keys=%d%s%s", bucket, page, query, marker), nil, nil).body, &l); err != nil {
			u.t.Fatal(err)
		}
		if n := len(l.Version) + len(l.DeleteMarker) + len(l.Prefixes); n > page || n < page && l.IsTruncated {
			u.t.Fatalf("%d on a page of %d", n, page)
		}
		out.Version, out.DeleteMarker, out.Prefixes = append(out.Version, l.Version...), append(out.DeleteMarker, l.DeleteMarker...), append(out.Prefixes, l.Prefixes...)
		if !l.IsTruncated {
			return out
		}
		marker = "&key-marker=" + esc(l.NextKeyMarker)
		if l.NextVersionIdMarker != "" {
			marker += "&version-id-marker=" + l.NextVersionIdMarker
		}
	}
}

func TestVersioning(t *testing.T) {
	g, a := setup(t)
	w := g.user(meta.User{Name: "writer", Grants: []meta.Grant{{Bucket: "bkt", Write: true}}})
	ro := g.user(meta.User{Name: "reader", Grants: []meta.Grant{{Bucket: "bkt"}}})
	if b := string(a.want(200, "GET", "/bkt?versioning", nil, nil).body); strings.Contains(b, "Status") {
		t.Error(b)
	}
	if h := a.want(200, "PUT", "/bkt/old", nil, []byte("old")).h; h.Get(hVersion) != "" {
		t.Error("an id without versioning")
	}
	if h := a.want(204, "DELETE", "/bkt/none", nil, nil).h; h.Get(hVersion)+h.Get(hMarker) != "" {
		t.Error("a marker without versioning")
	}
	a.fails(400, "InvalidArgument", "PUT", "/bkt?versioning", nil, []byte(versioningOff))
	for _, bad := range []string{"", "x", "<A/>", "<VersioningConfiguration/>", "<VersioningConfiguration><Status>on</Status></VersioningConfiguration>", versioningOn + versioningOn} {
		a.fails(400, "MalformedXML", "PUT", "/bkt?versioning", nil, []byte(bad))
	}
	for _, bad := range []string{"<MfaDelete>Enabled</MfaDelete>", "<Other/>"} {
		a.fails(501, "NotImplemented", "PUT", "/bkt?versioning", nil, []byte(strings.Replace(versioningOn, "</Status>", "</Status>"+bad, 1)))
	}
	w.fails(403, "AccessDenied", "PUT", "/bkt?versioning", nil, []byte(versioningOn))
	a.want(200, "PUT", "/bkt?versioning", nil, []byte(versioningOn))
	if b := string(ro.want(200, "GET", "/bkt?versioning", nil, nil).body); !strings.Contains(b, "<Status>Enabled</Status>") {
		t.Error(b)
	}

	// Three versions, one of them in several chunks, and what was there before.
	bodies := [][]byte{[]byte("old"), []byte("one"), random(3*cs + 5), {}}
	ids := []string{"null"}
	for _, b := range bodies[1:] {
		id := w.want(200, "PUT", "/bkt/old", []string{"X-Amz-Meta-N: " + fmt.Sprint(len(ids))}, b).h.Get(hVersion)
		if id == "" || slices.Contains(ids, id) {
			t.Fatalf("version id %q", id)
		}
		ids = append(ids, id)
	}
	for n, id := range ids {
		x := ro.has("/bkt/old?versionId="+id, bodies[n])
		if x.h.Get(hVersion) != id || n > 0 && x.h.Get("X-Amz-Meta-N") != fmt.Sprint(n) {
			t.Errorf("%s: %v", id, x.h)
		}
		if h := ro.want(200, "HEAD", "/bkt/old?versionId="+id, nil, nil).h; h.Get("Content-Length") != fmt.Sprint(len(bodies[n])) {
			t.Error(h)
		}
	}
	if x := ro.want(206, "GET", "/bkt/old?versionId="+ids[2], []string{"Range: bytes=65530-65545"}, nil); !bytes.Equal(x.body, bodies[2][65530:65546]) {
		t.Error("a part of a version is wrong")
	}
	if ro.has("/bkt/old", nil).h.Get(hVersion) != ids[3] {
		t.Error("the newest has another id")
	}
	a.fails(404, "NoSuchVersion", "GET", "/bkt/old?versionId=0000000000000001", nil, nil)
	a.fails(400, "InvalidArgument", "GET", "/bkt/old?versionId=x", nil, nil)
	a.fails(400, "InvalidArgument", "GET", "/bkt/old?versionId=", nil, nil)

	// Deleted, it is gone but for its versions.
	h := w.want(204, "DELETE", "/bkt/old", nil, nil).h
	marker := h.Get(hVersion)
	if marker == "" || h.Get(hMarker) != "true" {
		t.Fatal(h)
	}
	x := ro.want(404, "GET", "/bkt/old", nil, nil)
	if x.code() != "NoSuchKey" || x.h.Get(hMarker) != "true" || x.h.Get(hVersion) != marker {
		t.Errorf("%s %v", x.body, x.h)
	}
	if h := ro.want(405, "GET", "/bkt/old?versionId="+marker, nil, nil).h; h.Get(hMarker) != "true" || h.Get("Last-Modified") == "" {
		t.Error(h)
	}
	ro.want(405, "HEAD", "/bkt/old?versionId="+marker, nil, nil)
	if l := ro.versions("bkt", "", 2); len(l.Version) != 4 || len(l.DeleteMarker) != 1 || !l.DeleteMarker[0].IsLatest || l.Version[0].IsLatest ||
		l.Version[1].VersionId != ids[2] || l.Version[1].Size != 3*cs+5 || l.Version[3].VersionId != "null" {
		t.Errorf("%+v", l)
	}
	if b := a.want(200, "GET", "/bkt", nil, nil); strings.Contains(string(b.body), "<Key>") {
		t.Errorf("listed: %s", b.body)
	}
	a.fails(409, "BucketNotEmpty", "DELETE", "/bkt", nil, nil)

	// Without the marker it is back, and without its newest version the one before is.
	if h := w.want(204, "DELETE", "/bkt/old?versionId="+marker, nil, nil).h; h.Get(hMarker) != "true" || h.Get(hVersion) != marker {
		t.Error(h)
	}
	ro.has("/bkt/old", nil)
	if h := w.want(204, "DELETE", "/bkt/old?versionId="+ids[3], nil, nil).h; h.Get(hMarker) != "" || h.Get(hVersion) != ids[3] {
		t.Error(h)
	}
	if ro.has("/bkt/old", bodies[2]).h.Get(hVersion) != ids[2] {
		t.Error("back with another id")
	}
	ro.fails(403, "AccessDenied", "DELETE", "/bkt/old?versionId="+ids[1], nil, nil)

	// An older version is copied over it, whole and as a part.
	h = w.want(200, "PUT", "/bkt/old", []string{"X-Amz-Copy-Source: /bkt/old?versionId=" + ids[1]}, nil).h
	if h.Get(hVersion) == "" || h.Get(hCopied) != ids[1] {
		t.Error(h)
	}
	if ro.has("/bkt/old", bodies[1]).h.Get("X-Amz-Meta-N") != "1" {
		t.Error("without its metadata")
	}
	// New metadata makes a new version, and leaves the one there was as it is.
	w.want(200, "PUT", "/bkt/old", []string{"X-Amz-Copy-Source: /bkt/old", "X-Amz-Metadata-Directive: REPLACE", "X-Amz-Meta-N: new"}, nil)
	if l := ro.versions("bkt", "&prefix=ol", 1); len(l.Version) != 5 || ro.has("/bkt/old?versionId="+l.Version[1].VersionId, bodies[1]).h.Get("X-Amz-Meta-N") != "1" {
		t.Errorf("%+v", l)
	}
	w.fails(400, "InvalidRequest", "PUT", "/bkt/old", []string{"X-Amz-Copy-Source: /bkt/old"}, nil)

	id := uploadID(w.want(200, "POST", "/bkt/old?uploads", nil, nil))
	tag := w.want(200, "PUT", "/bkt/old?partNumber=1&uploadId="+id, []string{"X-Amz-Copy-Source: /bkt/old?versionId=" + ids[2]}, nil)
	_, etag, _ := strings.Cut(string(tag.body), "<ETag>")
	etag, _, _ = strings.Cut(etag, "</ETag>")
	complete := []byte("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + etag + "</ETag></Part></CompleteMultipartUpload>")
	first := w.want(200, "POST", "/bkt/old?uploadId="+id, nil, complete).h.Get(hVersion)
	if again := w.want(200, "POST", "/bkt/old?uploadId="+id, nil, complete).h.Get(hVersion); first == "" || again != first {
		t.Errorf("completed as %q and %q", first, again)
	}
	if ro.has("/bkt/old", bodies[2]).h.Get(hVersion) != first {
		t.Error("another version than was said")
	}

	// Many at once.
	w.want(200, "PUT", "/bkt/d/x", nil, []byte("x"))
	b := string(w.want(200, "POST", "/bkt?delete", nil, []byte("<Delete><Object><Key>d/x</Key></Object><Object><Key>old</Key><VersionId>"+ids[1]+"</VersionId></Object><Object><Key>old</Key><VersionId>zz</VersionId></Object></Delete>")).body)
	if strings.Count(b, "<Deleted>") != 2 || strings.Count(b, "<DeleteMarkerVersionId>") != 1 || !strings.Contains(b, "<VersionId>"+ids[1]) || !strings.Contains(b, "NoSuchVersion") {
		t.Error(b)
	}

	// Suspended: what is put is "null", and takes the place of the "null" there was.
	a.want(200, "PUT", "/bkt?versioning", nil, []byte(versioningOff))
	for range 2 {
		if v := w.want(200, "PUT", "/bkt/old", nil, []byte("null now")).h.Get(hVersion); v != "null" {
			t.Errorf("version %q", v)
		}
	}
	ro.has("/bkt/old?versionId=null", []byte("null now"))
	ro.has("/bkt/old?versionId="+first, bodies[2])
	if h := w.want(204, "DELETE", "/bkt/old", nil, nil).h; h.Get(hVersion) != "null" || h.Get(hMarker) != "true" {
		t.Error(h)
	}
	ro.want(405, "GET", "/bkt/old?versionId=null", nil, nil)

	if l := ro.versions("bkt", "&delimiter=/", 1); len(l.Prefixes) != 1 || l.Prefixes[0] != "d/" {
		t.Errorf("%+v", l)
	}
	a.fails(400, "InvalidArgument", "GET", "/bkt?versions&version-id-marker=null", nil, nil)
	a.fails(501, "NotImplemented", "GET", "/bkt?versions&delimiter=x", nil, nil)

	for _, v := range [][]listedVersion{ro.versions("bkt", "", 1000).Version, ro.versions("bkt", "", 1000).DeleteMarker} {
		for _, x := range v {
			w.want(204, "DELETE", "/bkt/"+x.Key+"?versionId="+x.VersionId, nil, nil)
		}
	}
	// What a marker hid may have come back meanwhile.
	for _, x := range ro.versions("bkt", "", 1000).Version {
		w.want(204, "DELETE", "/bkt/"+x.Key+"?versionId="+x.VersionId, nil, nil)
	}
	a.want(204, "DELETE", "/bkt", nil, nil)
}

func uploadID(a answer) string {
	_, id, _ := strings.Cut(string(a.body), "<UploadId>")
	id, _, _ = strings.Cut(id, "</UploadId>")
	return id
}

// A request whose answer was lost is asked again, and makes one version or marker.
func TestVersionsOnce(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/bkt?versioning", nil, []byte(versioningOn))
	lost := 0
	g.fail(func(what string) error {
		if (strings.Contains(what, "put-object") || strings.Contains(what, "remove-object")) && strings.HasPrefix(what, "after") && lost < 6 {
			lost++
			return errors.New("lost")
		}
		return nil
	})
	a.want(200, "PUT", "/bkt/k", nil, []byte("a"))
	a.want(200, "PUT", "/bkt/k", nil, []byte("b"))
	a.want(204, "DELETE", "/bkt/k", nil, nil)
	g.fail(nil)
	if l := a.versions("bkt", "", 1000); len(l.Version) != 2 || len(l.DeleteMarker) != 1 || lost == 0 {
		t.Errorf("%d answers lost: %+v", lost, l)
	}
}

// An object is read to its end although another takes its place meanwhile.
func TestVersionWhileRead(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/bkt?versioning", nil, []byte(versioningOn))
	data := random(20 * cs)
	a.want(200, "PUT", "/bkt/k", nil, data)
	r := g.request("GET", "/bkt/k", nil, nil)
	a.sign(r, hexsum(nil), time.Now())
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	a.want(200, "PUT", "/bkt/k", nil, []byte("new"))
	var b bytes.Buffer
	if _, err := b.ReadFrom(resp.Body); err != nil || !bytes.Equal(b.Bytes(), data) {
		t.Errorf("%d bytes, %v", b.Len(), err)
	}
}

func TestObjectLock(t *testing.T) {
	g, a := setup(t)
	a.fails(404, "ObjectLockConfigurationNotFoundError", "GET", "/bkt?object-lock", nil, nil)
	a.want(200, "PUT", "/bkt/k", nil, []byte("x"))
	in := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	gov := func(d time.Duration) []string {
		return []string{"X-Amz-Object-Lock-Mode: GOVERNANCE", "X-Amz-Object-Lock-Retain-Until-Date: " + in(d)}
	}
	hold := []string{"X-Amz-Object-Lock-Legal-Hold: ON"}
	a.fails(400, "InvalidRequest", "PUT", "/bkt/k", gov(time.Hour), []byte("x"))
	a.fails(400, "InvalidRequest", "PUT", "/bkt/k?legal-hold", nil, []byte("<LegalHold><Status>ON</Status></LegalHold>"))
	rule := func(s string) []byte {
		return []byte("<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled>" + s + "</ObjectLockConfiguration>")
	}
	a.fails(409, "InvalidBucketState", "PUT", "/bkt?object-lock", nil, rule(""))
	a.fails(400, "InvalidArgument", "PUT", "/locks", []string{"X-Amz-Bucket-Object-Lock-Enabled: maybe"}, nil)
	a.want(200, "PUT", "/locks", []string{"X-Amz-Bucket-Object-Lock-Enabled: true"}, nil)
	a.fails(409, "InvalidBucketState", "PUT", "/locks?versioning", nil, []byte(versioningOff))
	if b := string(a.want(200, "GET", "/locks?object-lock", nil, nil).body); !strings.Contains(b, "<ObjectLockEnabled>Enabled<") || strings.Contains(b, "<Rule>") {
		t.Error(b)
	}
	w := g.user(meta.User{Name: "writer", Grants: []meta.Grant{{Bucket: "locks", Write: true}}})
	w.fails(403, "AccessDenied", "PUT", "/locks?object-lock", nil, rule(""))

	del := func(u *user, status int, id string, headers ...string) {
		t.Helper()
		u.want(status, "DELETE", "/locks/k?versionId="+id, headers, nil)
	}
	id := w.want(200, "PUT", "/locks/k", gov(time.Hour), []byte("kept")).h.Get(hVersion)
	if h := w.has("/locks/k", []byte("kept")).h; h.Get(hLockMode) != "GOVERNANCE" || h.Get(hLockUntil) == "" || h.Get(hLockHold) != "" {
		t.Error(h)
	}
	bypass := "X-Amz-Bypass-Governance-Retention: true"
	del(w, 403, id)
	del(a, 403, id)
	del(w, 403, id, bypass)
	w.want(204, "DELETE", "/locks/k", nil, nil) // under a marker it is there still
	w.has("/locks/k?versionId="+id, []byte("kept"))
	ret := func(mode string, d time.Duration) []byte {
		return []byte("<Retention><Mode>" + mode + "</Mode><RetainUntilDate>" + in(d) + "</RetainUntilDate></Retention>")
	}
	at := "/locks/k?retention&versionId=" + id
	w.fails(403, "AccessDenied", "PUT", at, nil, ret("GOVERNANCE", time.Minute))
	w.fails(403, "AccessDenied", "PUT", at, nil, []byte("<Retention/>"))
	w.fails(400, "InvalidArgument", "PUT", at, nil, ret("GOVERNANCE", -time.Minute))
	w.fails(400, "MalformedXML", "PUT", at, nil, ret("governance", time.Hour))
	w.fails(403, "AccessDenied", "PUT", at, nil, ret("COMPLIANCE", 2*time.Hour)) // longer, but for good
	w.fails(400, "MalformedXML", "PUT", at, nil, []byte("<Retention><Mode>GOVERNANCE</Mode></Retention>"))
	w.want(200, "PUT", at, nil, ret("GOVERNANCE", 2*time.Hour))
	a.want(200, "PUT", at, []string{bypass}, ret("GOVERNANCE", time.Hour))
	if b := string(w.want(200, "GET", at, nil, nil).body); !strings.Contains(b, "<Mode>GOVERNANCE</Mode>") {
		t.Error(b)
	}
	b := string(a.want(200, "POST", "/locks?delete", nil, []byte("<Delete><Object><Key>k</Key><VersionId>"+id+"</VersionId></Object></Delete>")).body)
	if !strings.Contains(b, "AccessDenied") || strings.Contains(b, "<Deleted>") {
		t.Error(b)
	}
	del(a, 204, id, bypass)

	// Nobody ends one in compliance mode, and it can only get longer.
	id = w.want(200, "PUT", "/locks/k", []string{"X-Amz-Object-Lock-Mode: COMPLIANCE", "X-Amz-Object-Lock-Retain-Until-Date: " + in(time.Hour)}, []byte("c")).h.Get(hVersion)
	at = "/locks/k?retention&versionId=" + id
	del(a, 403, id, bypass)
	a.fails(403, "AccessDenied", "PUT", at, []string{bypass}, ret("GOVERNANCE", 3*time.Hour))
	a.fails(403, "AccessDenied", "PUT", at, []string{bypass}, ret("COMPLIANCE", time.Minute))
	w.want(200, "PUT", at, nil, ret("COMPLIANCE", 2*time.Hour))
	// Its time is the log's: this server's clock has no part in it.
	g.s.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	del(a, 403, id)

	// Held.
	id = w.want(200, "PUT", "/locks/h", hold, []byte("h")).h.Get(hVersion)
	at = "/locks/h?legal-hold&versionId=" + id
	a.fails(403, "AccessDenied", "DELETE", "/locks/h?versionId="+id, []string{bypass}, nil)
	if b := string(w.want(200, "GET", at, nil, nil).body); !strings.Contains(b, "<Status>ON<") {
		t.Error(b)
	}
	w.fails(404, "NoSuchObjectLockConfiguration", "GET", "/locks/h?retention", nil, nil)
	w.fails(400, "MalformedXML", "PUT", at, nil, []byte("<LegalHold><Status>MAYBE</Status></LegalHold>"))
	w.want(200, "PUT", at, nil, []byte("<LegalHold><Status>OFF</Status></LegalHold>"))
	if b := string(w.want(200, "GET", at, nil, nil).body); !strings.Contains(b, "<Status>OFF<") {
		t.Error(b)
	}
	w.want(204, "DELETE", "/locks/h?versionId="+id, nil, nil)

	// By the bucket's rule, also for copies and what comes in parts.
	for _, bad := range []string{"<Rule/>", "<Rule><DefaultRetention><Mode>GOVERNANCE</Mode></DefaultRetention></Rule>",
		"<Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>1</Days><Years>1</Years></DefaultRetention></Rule>", "<Rule><DefaultRetention><Mode>X</Mode><Days>1</Days></DefaultRetention></Rule>"} {
		a.fails(400, "MalformedXML", "PUT", "/locks?object-lock", nil, rule(bad))
	}
	a.fails(400, "InvalidArgument", "PUT", "/locks?object-lock", nil, rule("<Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>0</Days></DefaultRetention></Rule>"))
	a.want(200, "PUT", "/locks?object-lock", nil, rule("<Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>3</Days></DefaultRetention></Rule>"))
	if b := string(a.want(200, "GET", "/locks?object-lock", nil, nil).body); !strings.Contains(b, "<Days>3</Days>") || strings.Contains(b, "Years") {
		t.Error(b)
	}
	w.want(200, "PUT", "/locks/r", nil, []byte("r"))
	w.want(200, "PUT", "/locks/s", []string{"X-Amz-Copy-Source: /locks/r"}, nil)
	up := uploadID(w.want(200, "POST", "/locks/u?uploads", hold, nil))
	etag := w.want(200, "PUT", "/locks/u?partNumber=1&uploadId="+up, nil, []byte("part")).h.Get("Etag")
	w.want(200, "POST", "/locks/u?uploadId="+up, nil, []byte("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+etag+"</ETag></Part></CompleteMultipartUpload>"))
	for _, k := range []string{"r", "s", "u"} {
		h := w.want(200, "HEAD", "/locks/"+k, nil, nil).h
		until, _ := time.Parse(time.RFC3339, h.Get(hLockUntil))
		if d := time.Until(until); h.Get(hLockMode) != "GOVERNANCE" || d < 71*time.Hour || d > 73*time.Hour || (h.Get(hLockHold) == "ON") != (k == "u") {
			t.Errorf("%s: %v", k, h)
		}
	}
	a.fails(501, "NotImplemented", "GET", "/locks/r", hold, nil)
	a.fails(501, "NotImplemented", "GET", "/locks/r", []string{bypass}, nil)
	a.fails(501, "NotImplemented", "PUT", "/locks/folder/", hold, nil)
	a.fails(409, "BucketNotEmpty", "DELETE", "/locks", nil, nil)
}

func TestTags(t *testing.T) {
	g, a := setup(t)
	ro := g.user(meta.User{Name: "reader", Grants: []meta.Grant{{Bucket: "bkt"}}})
	set := func(m ...string) []byte {
		s := "<Tagging><TagSet>"
		for n := 0; n < len(m); n += 2 {
			s += "<Tag><Key>" + m[n] + "</Key><Value>" + m[n+1] + "</Value></Tag>"
		}
		return []byte(s + "</TagSet></Tagging>")
	}
	has := func(target, want string) {
		t.Helper()
		var x struct {
			Tag []struct{ Key, Value string } `xml:"TagSet>Tag"`
		}
		if err := xml.Unmarshal(ro.want(200, "GET", target, nil, nil).body, &x); err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, y := range x.Tag {
			got += y.Key + "=" + y.Value + ";"
		}
		if got != want {
			t.Errorf("%s: %q, not %q", target, got, want)
		}
	}
	h := a.want(200, "PUT", "/bkt/k", []string{"X-Amz-Tagging: b=2&a%20x=1%261", "X-Amz-Meta-M: m"}, []byte("x")).h
	has("/bkt/k?tagging", "a x=1&1;b=2;")
	if x := ro.has("/bkt/k", []byte("x")); x.h.Get("X-Amz-Tagging-Count") != "2" {
		t.Error(x.h)
	}
	a.want(200, "PUT", "/bkt/k?tagging", nil, set("c", ""))
	has("/bkt/k?tagging", "c=;")
	if ro.has("/bkt/k", []byte("x")).h.Get("Etag") != h.Get("Etag") {
		t.Error("another ETag")
	}
	ro.fails(403, "AccessDenied", "PUT", "/bkt/k?tagging", nil, set())
	a.fails(404, "NoSuchKey", "PUT", "/bkt/none?tagging", nil, set())
	a.fails(404, "NoSuchKey", "GET", "/bkt/none?tagging", nil, nil)
	var many []string
	for n := range 11 {
		many = append(many, fmt.Sprint(n), "")
	}
	for _, bad := range [][]byte{set("a", "1", "a", "2"), set("", "1"), set(strings.Repeat("k", 129), ""), set("k", strings.Repeat("v", 257))} {
		a.fails(400, "InvalidTag", "PUT", "/bkt/k?tagging", nil, bad)
	}
	a.fails(400, "BadRequest", "PUT", "/bkt/k?tagging", nil, set(many...))
	a.fails(400, "MalformedXML", "PUT", "/bkt/k?tagging", nil, []byte("<Tagging/>"))
	a.fails(400, "InvalidArgument", "PUT", "/bkt/z", []string{"X-Amz-Tagging: a=1&a=2"}, []byte("x"))

	// Copies have them, unless they are given others.
	a.want(200, "PUT", "/bkt/l", []string{"X-Amz-Copy-Source: /bkt/k"}, nil)
	has("/bkt/l?tagging", "c=;")
	a.want(200, "PUT", "/bkt/l", []string{"X-Amz-Copy-Source: /bkt/k", "X-Amz-Tagging-Directive: REPLACE", "X-Amz-Tagging: d=4"}, nil)
	has("/bkt/l?tagging", "d=4;")
	a.want(200, "PUT", "/bkt/l", []string{"X-Amz-Copy-Source: /bkt/l", "X-Amz-Tagging-Directive: REPLACE", "X-Amz-Tagging: e=5"}, nil)
	has("/bkt/l?tagging", "e=5;")
	if ro.has("/bkt/l", []byte("x")).h.Get("X-Amz-Meta-M") != "m" {
		t.Error("the metadata went with the tags")
	}
	a.want(200, "PUT", "/bkt/l", []string{"X-Amz-Copy-Source: /bkt/l", "X-Amz-Metadata-Directive: REPLACE", "X-Amz-Meta-M: n"}, nil)
	has("/bkt/l?tagging", "e=5;")
	up := uploadID(a.want(200, "POST", "/bkt/u?uploads", []string{"X-Amz-Tagging: p=1"}, nil))
	etag := a.want(200, "PUT", "/bkt/u?partNumber=1&uploadId="+up, nil, []byte("part")).h.Get("Etag")
	a.want(200, "POST", "/bkt/u?uploadId="+up, nil, []byte("<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+etag+"</ETag></Part></CompleteMultipartUpload>"))
	has("/bkt/u?tagging", "p=1;")
	a.want(204, "DELETE", "/bkt/u?tagging", nil, nil)
	has("/bkt/u?tagging", "")

	// Each version has its own.
	a.want(200, "PUT", "/bkt?versioning", nil, []byte(versioningOn))
	a.want(200, "PUT", "/bkt/k", nil, []byte("y"))
	has("/bkt/k?tagging", "")
	has("/bkt/k?tagging&versionId=null", "c=;")
	a.want(200, "PUT", "/bkt/k?tagging&versionId=null", nil, set("f", "6"))
	has("/bkt/k?tagging&versionId=null", "f=6;")
	id := a.want(204, "DELETE", "/bkt/k", nil, nil).h.Get(hVersion)
	a.fails(405, "MethodNotAllowed", "PUT", "/bkt/k?tagging&versionId="+id, nil, set())
}
