package s3

import (
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/policy"
)

func said(statements ...string) []byte {
	return []byte(`{"Version":"2012-10-17","Statement":[{` + strings.Join(statements, "},{") + `}]}`)
}

const (
	inBkt  = `,"Resource":["arn:aws:s3:::bkt","arn:aws:s3:::bkt/*"]`
	toAnna = `"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/anna"}`
	toAll  = `"Effect":"Allow","Principal":"*"`
	noOne  = `"Effect":"Deny","Principal":"*"`
)

func TestPolicy(t *testing.T) {
	g, a := setup(t)
	anna := g.user(meta.User{Name: "anna"})
	bob := g.user(meta.User{Name: "bob", Grants: []meta.Grant{{Bucket: "bkt", Write: true}}})
	a.want(200, "PUT", "/bkt/pub/a", nil, []byte("a"))
	a.want(200, "PUT", "/bkt/secret/b", nil, []byte("b"))
	set := func(statements ...string) {
		t.Helper()
		a.want(204, "PUT", "/bkt?policy", nil, said(statements...))
	}

	// Its own operations are for S3 admins.
	a.fails(404, "NoSuchBucketPolicy", "GET", "/bkt?policy", nil, nil)
	a.fails(404, "NoSuchBucket", "GET", "/none?policy", nil, nil)
	a.fails(400, "MalformedPolicy", "PUT", "/bkt?policy", nil, []byte("{}"))
	a.fails(400, "MalformedPolicy", "PUT", "/bkt?policy", nil, said(toAll+`,"Action":"s3:GetObject","Resource":"arn:aws:s3:::other/*"`))
	if b := string(a.want(400, "PUT", "/bkt?policy", nil, said(toAll+`,"Action":"s3:GetObject"`+inBkt+`,"Condition":{"DateLessThan":{"aws:CurrentTime":"2030-01-01T00:00:00Z"}}`)).body); !strings.Contains(b, "DateLessThan") {
		t.Error(b)
	}
	a.fails(400, "MalformedPolicy", "PUT", "/bkt?policy", nil, []byte(strings.Repeat(" ", policy.MaxSize)+string(said(toAll+`,"Action":"s3:GetObject"`+inBkt))))
	text := said(toAnna + `,"Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt/pub/*"`)
	bob.fails(403, "AccessDenied", "PUT", "/bkt?policy", nil, text)
	anna.fails(403, "AccessDenied", "GET", "/bkt/pub/a", nil, nil)
	a.want(204, "PUT", "/bkt?policy", nil, text)
	if x := a.want(200, "GET", "/bkt?policy", nil, nil); string(x.body) != string(text) || x.h.Get("Content-Type") != "application/json" {
		t.Errorf("%s %v", x.body, x.h)
	}
	bob.fails(403, "AccessDenied", "GET", "/bkt?policy", nil, nil)
	bob.fails(403, "AccessDenied", "DELETE", "/bkt?policy", nil, nil)
	if b, err := g.c.Bucket(t.Context(), "bkt"); err != nil || !b.Policy {
		t.Errorf("%+v %v", b, err)
	}

	// It adds to what the users may do.
	anna.has("/bkt/pub/a", []byte("a"))
	anna.want(200, "HEAD", "/bkt/pub/a", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt/secret/b", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt", nil, nil)
	anna.fails(403, "AccessDenied", "PUT", "/bkt/pub/a", nil, []byte("x"))
	anna.fails(403, "AccessDenied", "DELETE", "/bkt/pub/a", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt/pub/missing", nil, nil) // not told that it is
	bob.has("/bkt/secret/b", []byte("b"))
	bob.fails(404, "NoSuchKey", "GET", "/bkt/pub/missing", nil, nil)

	// What is denied counts most, also for admins, who can still change it.
	set(noOne + `,"Action":"s3:*","Resource":"arn:aws:s3:::bkt/secret/*"`)
	for _, u := range []*user{a, bob} {
		u.fails(403, "AccessDenied", "GET", "/bkt/secret/b", nil, nil)
		u.fails(403, "AccessDenied", "PUT", "/bkt/secret/b", nil, []byte("x"))
		u.fails(403, "AccessDenied", "DELETE", "/bkt/secret/b", nil, nil)
		u.fails(403, "AccessDenied", "PUT", "/bkt/c", []string{"X-Amz-Copy-Source: /bkt/secret/b"}, nil)
		u.fails(403, "AccessDenied", "PUT", "/bkt/secret/c", []string{"X-Amz-Copy-Source: /bkt/pub/a"}, nil)
		u.fails(403, "AccessDenied", "POST", "/bkt/secret/b?uploads=", nil, nil)
		u.has("/bkt/pub/a", []byte("a"))
	}
	x := bob.want(200, "POST", "/bkt?delete=", nil, []byte("<Delete><Object><Key>secret/b</Key></Object><Object><Key>pub/none</Key></Object></Delete>"))
	if s := string(x.body); strings.Count(s, "<Code>AccessDenied</Code>") != 1 || strings.Count(s, "<Deleted>") != 1 {
		t.Error(s)
	}
	anna.fails(403, "AccessDenied", "GET", "/bkt/pub/a", nil, nil) // the one before is gone
	set(noOne + `,"Action":"s3:*"` + inBkt)
	a.fails(403, "AccessDenied", "GET", "/bkt", nil, nil)
	a.fails(403, "AccessDenied", "DELETE", "/bkt", nil, nil)
	a.want(200, "GET", "/bkt?policy", nil, nil)

	// Nor by a snapshot.
	set(noOne+`,"Action":"s3:*","Resource":"arn:aws:s3:::bkt/secret/*"`, noOne+`,"Action":"s3:ListBucket","Resource":"arn:aws:s3:::bkt","Condition":{"StringLike":{"s3:prefix":"secret/*"}}`,
		toAnna+`,"Action":["s3:GetObject","s3:ListBucket"]`+inBkt)
	if err := takeSnapshot(g, "bkt", "one"); err != nil {
		t.Fatal(err)
	}
	bob.has("/bkt/.snapshots/one/pub/a", []byte("a"))
	bob.fails(403, "AccessDenied", "GET", "/bkt/.snapshots/one/secret/b", nil, nil)
	bob.want(200, "GET", "/bkt?prefix=.snapshots/one/", nil, nil)
	bob.fails(403, "AccessDenied", "GET", "/bkt?prefix=.snapshots/one/secret/", nil, nil)
	anna.has("/bkt/pub/a", []byte("a"))
	anna.want(200, "GET", "/bkt", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt/.snapshots/one/pub/a", nil, nil)
	for _, p := range []string{".snapshots", ".snapshots/", ".snapshots/one/"} {
		anna.fails(403, "AccessDenied", "GET", "/bkt?prefix="+p, nil, nil)
	}
	for _, q := range []string{"prefix=.snap", "prefix=.", "marker=.snapshot", "list-type=2&start-after=.snapshots/", "delimiter=/"} {
		if b := string(anna.want(200, "GET", "/bkt?"+q, nil, nil).body); strings.Contains(b, "one/") || strings.Contains(b, "<Key>.snap") || strings.Contains(b, "<CommonPrefixes><Prefix>.snap") {
			t.Errorf("%s: %s", q, b)
		}
	}

	a.want(204, "DELETE", "/bkt?policy", nil, nil)
	a.fails(404, "NoSuchBucketPolicy", "GET", "/bkt?policy", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt/pub/a", nil, nil)
	a.has("/bkt/secret/b", []byte("b"))
}

func takeSnapshot(g *rig, bucket, name string) error {
	_, err := g.c.TakeSnapshot(g.t.Context(), &meta.TakeSnapshot{Bucket: bucket, Name: name})
	return err
}

// Requests without a signature.
func TestAnonymous(t *testing.T) {
	g, a := setup(t)
	do := func(status int, method, target string, headers []string, body []byte) answer {
		t.Helper()
		x := send(g.request(method, target, headers, body))
		if x.err != nil || x.status != status {
			t.Fatalf("%s %s: %d %s %v, want %d", method, target, x.status, x.body, x.err, status)
		}
		return x
	}
	a.want(200, "PUT", "/bkt/pub/a", nil, []byte("a"))
	a.want(200, "PUT", "/bkt/b", nil, []byte("b"))
	closed := func() {
		t.Helper()
		for _, x := range []string{"GET /", "GET /bkt", "HEAD /bkt", "GET /none", "GET /bkt/pub/a", "GET /bkt?policy", "GET /bkt?acl", "PUT /bkt", "PUT /new", "PUT /bkt/x", "DELETE /bkt", "DELETE /bkt/b", "POST /bkt?delete", "POST /bkt/x?uploads"} {
			m, target, _ := strings.Cut(x, " ")
			do(403, m, target, nil, nil)
		}
	}
	closed()
	a.want(204, "PUT", "/bkt?policy", nil, said(toAll+`,"Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt/pub/*"`))
	if x := do(200, "GET", "/bkt/pub/a", nil, nil); string(x.body) != "a" {
		t.Errorf("%s", x.body)
	}
	do(206, "GET", "/bkt/pub/a", []string{"Range: bytes=0-0"}, nil)
	for _, x := range []string{"GET /bkt/b", "GET /bkt/pub/none", "GET /bkt", "GET /", "PUT /bkt/pub/a", "DELETE /bkt/pub/a", "GET /bkt?policy", "PUT /bkt?policy", "GET /bkt/pub/a?tagging"} {
		m, target, _ := strings.Cut(x, " ")
		do(403, m, target, nil, nil)
	}
	// A wrong signature isn't none.
	wrong := &user{g, creds{"KEYNONE", "x", "us-east-1"}}
	wrong.fails(403, "InvalidAccessKeyId", "GET", "/bkt/pub/a", nil, nil)

	// Everything that can be allowed.
	a.want(204, "PUT", "/bkt?policy", nil, said(toAll+`,"Action":"s3:*"`+inBkt))
	do(200, "GET", "/bkt?list-type=2&fetch-owner=true", nil, nil)
	do(200, "PUT", "/bkt/up", []string{"X-Amz-Tagging: k=v"}, []byte("text"))
	do(400, "PUT", "/bkt/up", []string{"X-Amz-Content-Sha256: " + hexsum([]byte("other"))}, []byte("text"))
	do(403, "PUT", "/bkt/up", []string{"X-Amz-Content-Sha256: " + streamingSigned}, []byte("text"))
	do(200, "PUT", "/bkt/copy", []string{"X-Amz-Copy-Source: /bkt/up"}, nil)
	if x := do(200, "GET", "/bkt/copy", nil, nil); string(x.body) != "text" || x.h.Get("X-Amz-Tagging-Count") != "1" {
		t.Errorf("%s %v", x.body, x.h)
	}
	x := do(200, "POST", "/bkt/parts?uploads=", nil, nil)
	_, id, _ := strings.Cut(string(x.body), "<UploadId>")
	id = id[:strings.Index(id, "<")]
	p := do(200, "PUT", "/bkt/parts?partNumber=1&uploadId="+id, nil, []byte("part"))
	do(200, "POST", "/bkt/parts?uploadId="+id, nil, partsXML(completed{PartNumber: 1, ETag: p.h.Get("Etag")}))
	a.has("/bkt/parts", []byte("part"))
	do(200, "POST", "/bkt?delete=", nil, []byte("<Delete><Object><Key>parts</Key></Object></Delete>"))
	a.want(404, "GET", "/bkt/parts", nil, nil)
	do(404, "GET", "/bkt/none", nil, nil) // as it can list them
	for _, x := range []string{"GET /", "DELETE /bkt", "PUT /bkt?versioning", "PUT /bkt?lifecycle", "PUT /bkt?policy", "DELETE /bkt?policy", "PUT /new"} {
		m, target, _ := strings.Cut(x, " ")
		do(403, m, target, nil, nil)
	}

	// Where files have owners, nobody in particular has none of them.
	yes := true
	if _, err := g.c.UpdateBucket(t.Context(), &meta.UpdateBucket{Name: "bkt", Posix: &yes}); err != nil {
		t.Fatal(err)
	}
	do(403, "GET", "/bkt/b", nil, nil)
	a.has("/bkt/b", []byte("b"))
	a.want(204, "DELETE", "/bkt?policy", nil, nil)
	closed()
}

func TestPolicyDetails(t *testing.T) {
	g, a := setup(t)
	anna := g.user(meta.User{Name: "anna"})
	bob := g.user(meta.User{Name: "bob", Grants: []meta.Grant{{Bucket: "*", Write: true}}})
	a.want(200, "PUT", "/other", nil, nil)
	a.want(200, "PUT", "/bkt?versioning", nil, []byte(versioningOn))
	v1 := a.want(200, "PUT", "/bkt/a", []string{"X-Amz-Tagging: k=v"}, []byte("1")).h.Get(hVersion)
	a.want(200, "PUT", "/bkt/a", []string{"X-Amz-Tagging: k=v"}, []byte("2"))
	set := func(statements ...string) {
		t.Helper()
		a.want(204, "PUT", "/bkt?policy", nil, said(statements...))
	}

	// Versions, tags and locks have actions of their own.
	set(toAnna + `,"Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::bkt/*"`)
	anna.has("/bkt/a", []byte("2"))
	anna.fails(403, "AccessDenied", "GET", "/bkt/a?versionId="+v1, nil, nil)
	anna.want(200, "PUT", "/bkt/b", nil, []byte("b"))
	anna.fails(403, "AccessDenied", "PUT", "/bkt/b", []string{"X-Amz-Tagging: k=v"}, []byte("b"))
	anna.fails(403, "AccessDenied", "PUT", "/bkt/b", []string{"X-Amz-Object-Lock-Legal-Hold: ON"}, []byte("b"))
	anna.fails(403, "AccessDenied", "PUT", "/bkt/b", []string{"X-Amz-Object-Lock-Mode: GOVERNANCE", "X-Amz-Object-Lock-Retain-Until-Date: 2040-01-01T00:00:00Z"}, []byte("b"))
	anna.fails(403, "AccessDenied", "PUT", "/bkt/c", []string{"X-Amz-Copy-Source: /bkt/a"}, nil) // it would take the tags along
	anna.want(200, "PUT", "/bkt/c", []string{"X-Amz-Copy-Source: /bkt/a", "X-Amz-Tagging-Directive: REPLACE"}, nil)
	anna.fails(403, "AccessDenied", "PUT", "/other/c", []string{"X-Amz-Copy-Source: /bkt/a", "X-Amz-Tagging-Directive: REPLACE"}, nil)
	anna.fails(403, "AccessDenied", "PUT", "/bkt/c", []string{"X-Amz-Copy-Source: /other/a"}, nil)
	anna.fails(403, "AccessDenied", "PUT", "/bkt/c", []string{"X-Amz-Copy-Source: /bkt/none"}, nil)
	set(toAnna + `,"Action":["s3:GetObject*","s3:DeleteObjectVersion"],"Resource":"arn:aws:s3:::bkt/*"`)
	anna.has("/bkt/a?versionId="+v1, []byte("1"))
	anna.want(200, "GET", "/bkt/a?tagging&versionId="+v1, nil, nil)
	anna.fails(403, "AccessDenied", "DELETE", "/bkt/a", nil, nil)
	x := anna.want(200, "POST", "/bkt?delete=", nil, []byte("<Delete><Object><Key>a</Key></Object><Object><Key>a</Key><VersionId>"+v1+"</VersionId></Object></Delete>"))
	if s := string(x.body); strings.Count(s, "<Code>AccessDenied</Code>") != 1 || strings.Count(s, "<Deleted>") != 1 {
		t.Error(s)
	}
	a.fails(404, "NoSuchVersion", "GET", "/bkt/a?versionId="+v1, nil, nil)

	// A lock's bypass can be taken from admins, and isn't given to others.
	a.want(200, "PUT", "/locked", []string{"X-Amz-Bucket-Object-Lock-Enabled: true"}, nil)
	until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	v := a.want(200, "PUT", "/locked/a", []string{"X-Amz-Object-Lock-Mode: GOVERNANCE", "X-Amz-Object-Lock-Retain-Until-Date: " + until}, []byte("1")).h.Get(hVersion)
	in := `,"Resource":"arn:aws:s3:::locked/*"`
	a.want(204, "PUT", "/locked?policy", nil, said(toAnna+`,"Action":"s3:*"`+in, noOne+`,"Action":"s3:BypassGovernanceRetention"`+in))
	bypass := []string{"X-Amz-Bypass-Governance-Retention: true"}
	for _, u := range []*user{a, bob, anna} {
		u.fails(403, "AccessDenied", "DELETE", "/locked/a?versionId="+v, bypass, nil)
	}
	del := []byte("<Delete><Object><Key>a</Key><VersionId>" + v + "</VersionId></Object></Delete>")
	if s := string(a.want(200, "POST", "/locked?delete=", bypass, del).body); !strings.Contains(s, "AccessDenied") {
		t.Error(s)
	}
	a.want(204, "PUT", "/locked?policy", nil, said(toAnna+`,"Action":"s3:*"`+in))
	anna.fails(403, "AccessDenied", "DELETE", "/locked/a?versionId="+v, bypass, nil)
	a.want(204, "DELETE", "/locked/a?versionId="+v, bypass, nil)

	// Conditions.
	set(noOne + `,"Action":"s3:*"` + inBkt + `,"Condition":{"NotIpAddress":{"aws:SourceIp":["127.0.0.0/8","::1"]}}`)
	bob.has("/bkt/a", []byte("2"))
	set(noOne + `,"Action":"s3:*"` + inBkt + `,"Condition":{"IpAddress":{"aws:SourceIp":["127.0.0.0/8","::1"]}}`)
	bob.fails(403, "AccessDenied", "GET", "/bkt/a", nil, nil)
	bob.fails(403, "AccessDenied", "GET", "/bkt/a", []string{"X-Forwarded-For: 10.0.0.1"}, nil)
	set(noOne + `,"Action":"s3:*"` + inBkt + `,"Condition":{"Bool":{"aws:SecureTransport":"false"}}`)
	bob.fails(403, "AccessDenied", "GET", "/bkt/a", nil, nil)
	set(toAnna + `,"Action":"s3:ListBucket","Resource":"arn:aws:s3:::bkt","Condition":{"StringEquals":{"s3:prefix":["","home/"],"s3:delimiter":"/"}}`)
	anna.want(200, "GET", "/bkt?prefix=home/&delimiter=/", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt?prefix=home/", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt?prefix=home&delimiter=/", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt", nil, nil)

	// Another server notices within some seconds.
	if _, err := g.c.SetPolicy(t.Context(), "bkt", string(said(noOne+`,"Action":"s3:GetObject"`+inBkt))); err != nil {
		t.Fatal(err)
	}
	g.s.policies.mu.Lock()
	for _, e := range g.s.policies.m {
		e.at = e.at.Add(-policyLasts)
	}
	g.s.policies.mu.Unlock()
	bob.fails(403, "AccessDenied", "GET", "/bkt/a", nil, nil)

	// One that another version has set.
	body := meta.Encode(&meta.SetPolicy{Bucket: "bkt", Text: `{"Version":"2040-01-01"}`})
	if r, err := g.cluster.Apply(&meta.Command{Op: "bucket-policy", Now: time.Now().UnixNano(), Body: body}); err != nil || r.Err != nil {
		t.Fatal(r, err)
	}
	g.s.policies.forget("bkt")
	bob.fails(403, "AccessDenied", "GET", "/bkt/a", nil, nil)
	a.want(200, "GET", "/bkt?policy", nil, nil)
	a.want(204, "DELETE", "/bkt?policy", nil, nil)
	bob.has("/bkt/a", []byte("2"))
}

func TestACLs(t *testing.T) {
	g, a := setup(t)
	bob := g.user(meta.User{Name: "bob", Grants: []meta.Grant{{Bucket: "bkt", Write: true}}})
	for _, v := range []string{"private", "bucket-owner-full-control"} {
		bob.want(200, "PUT", "/bkt/a", []string{"X-Amz-Acl: " + v}, []byte("a"))
	}
	for _, h := range []string{"X-Amz-Acl: public-read", "X-Amz-Acl: public-read-write", "X-Amz-Acl: authenticated-read", "X-Amz-Acl: bucket-owner-read", "X-Amz-Acl: x", `X-Amz-Grant-Read: uri="http://acs.amazonaws.com/groups/global/AllUsers"`} {
		bob.fails(400, "AccessControlListNotSupported", "PUT", "/bkt/b", []string{h}, []byte("b"))
		a.fails(400, "AccessControlListNotSupported", "PUT", "/new", []string{h}, nil)
	}
	a.want(404, "HEAD", "/bkt/b", nil, nil)
	a.want(404, "HEAD", "/new", nil, nil)
	for _, target := range []string{"/bkt?acl", "/bkt/a?acl"} {
		s := string(bob.want(200, "GET", target, nil, nil).body)
		if !strings.Contains(s, "<Permission>FULL_CONTROL</Permission>") || !strings.Contains(s, `xsi:type="CanonicalUser"`) || strings.Count(s, "<ID>bucket-owner</ID>") != 2 {
			t.Error(s)
		}
		a.fails(400, "AccessControlListNotSupported", "PUT", target, nil, []byte("<AccessControlPolicy/>"))
	}
	bob.fails(403, "AccessDenied", "PUT", "/bkt?acl", nil, nil)
	bob.fails(404, "NoSuchKey", "GET", "/bkt/none?acl", nil, nil)
	a.fails(404, "NoSuchBucket", "GET", "/none?acl", nil, nil)
}

// Each operation is asked about by a name that policies know, or sees to that
// itself.
func TestActions(t *testing.T) {
	ops := []*operation{opHeadBucket, opLocation, opList, opListUploads, opGet, opPut, opCopy, opDelete, opStartUpload, opPutPart, opCopyPart, opListParts, opCompleteUpload, opAbortUpload, opDeleteBucket}
	for _, x := range about {
		for _, o := range x.by {
			ops = append(ops, o)
		}
	}
	for _, o := range ops {
		for _, v := range []string{"", "null"} {
			k, ok := policy.Actions[ofVersion(o.action, v)]
			if !ok || k.Admin != (o.access == admin) {
				t.Errorf("%q %v %v", o.action, ok, k)
			}
		}
	}
	for _, o := range []*operation{opListBuckets, opCreateBucket, opDeleteObjects} {
		if o.action != "" || o.access != anyone {
			t.Errorf("%+v", o)
		}
	}
}
