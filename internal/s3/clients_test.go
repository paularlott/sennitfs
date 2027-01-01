package s3

import (
	"encoding/xml"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// What the AWS command line, boto3 and Ceph's tests found: see test/s3clients.sh.
func TestClients(t *testing.T) {
	g, a := setup(t)
	data := random(3 * cs)

	// Names of metadata arrive as they were sent. Go's client would change them.
	r := a.want(200, "PUT", "/bkt/k", []string{"x-amz-meta-colour: blue"}, data)
	h := http.Header{}
	i, err := g.c.Path(t.Context(), "bkt", "k")
	if err != nil {
		t.Fatal(err)
	}
	objectHeaders(h, i)
	if len(h["x-amz-meta-colour"]) != 1 || len(h["x-amz-meta-uid"]) != 1 {
		t.Error(h)
	}
	// A checksum is answered, whichever it is.
	for _, c := range []string{"sha256", "crc32"} {
		sum := b64(c, data)
		if got := a.want(200, "PUT", "/bkt/sum", []string{checksumPrefix + c + ": " + sum}, data).h.Get(checksumPrefix + c); got != sum {
			t.Errorf("%s: %q", c, got)
		}
	}

	// The time in Date, as boto3 writes it, and nothing in X-Amz-Date.
	now := time.Now().UTC().Truncate(time.Second)
	rq, _ := http.NewRequest("GET", g.http.URL+"/bkt/k", nil)
	date, stamp, none := now.Format("Mon, 02 Jan 2006 15:04:05 -0000"), now.Format(amzDateFormat), hexsum(nil)
	rq.Header.Set("Date", date)
	rq.Header.Set("X-Amz-Content-Sha256", none)
	names := "date;host;x-amz-content-sha256"
	sig := a.finish("GET\n/bkt/k\n\ndate:"+date+"\nhost:"+rq.Host+"\nx-amz-content-sha256:"+none+"\n\n"+names+"\n"+none, stamp)
	rq.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+a.key+"/"+a.scope(stamp)+", SignedHeaders="+names+", Signature="+sig)
	if re, err := http.DefaultClient.Do(rq); err != nil || re.StatusCode != 200 {
		t.Error(re, err)
	} else {
		re.Body.Close()
	}

	// By number of a part.
	x := a.want(206, "GET", "/bkt/k?partNumber=1", nil, nil)
	if string(x.body) != string(data) {
		t.Error("another content")
	}
	a.fails(416, "InvalidPartNumber", "GET", "/bkt/k?partNumber=2", nil, nil)
	a.fails(400, "InvalidArgument", "GET", "/bkt/k?partNumber=0", nil, nil)
	a.fails(400, "InvalidRequest", "GET", "/bkt/k?partNumber=1", []string{"Range: bytes=0-1"}, nil)
	a.want(200, "PUT", "/bkt/empty", nil, nil)
	a.want(200, "GET", "/bkt/empty?partNumber=1", nil, nil)

	b := string(a.want(200, "GET", "/bkt/k?attributes", []string{"X-Amz-Object-Attributes: ETag,ObjectSize,Checksum"}, nil).body)
	if !strings.Contains(b, "<ETag>"+strings.Trim(r.h.Get("Etag"), `"`)+"</ETag>") || !strings.Contains(b, "<ObjectSize>") || strings.Contains(b, "StorageClass") {
		t.Error(b)
	}
	a.fails(400, "InvalidArgument", "GET", "/bkt/k?attributes", nil, nil)
	a.fails(404, "NoSuchKey", "GET", "/bkt/none?attributes", []string{"X-Amz-Object-Attributes: ETag"}, nil)

	// A condition that isn't known must not be passed over.
	b = string(a.want(200, "POST", "/bkt?delete", nil, []byte("<Delete><Object><Key>k</Key><Size>1</Size></Object></Delete>")).body)
	if !strings.Contains(b, "NotImplemented") {
		t.Error(b)
	}
	a.has("/bkt/k", data)
}

func TestListBuckets(t *testing.T) {
	g, a := setup(t)
	for _, n := range []string{"c-1", "c-2", "c-3", "d-4"} {
		a.want(200, "PUT", "/"+n, nil, nil)
	}
	u := g.user(meta.User{Name: "some", Grants: []meta.Grant{{Bucket: "c-1"}, {Bucket: "c-3"}}})
	list := func(u *user, query string) (names []string) {
		token := ""
		for {
			var l struct {
				Names             []string `xml:"Buckets>Bucket>Name"`
				ContinuationToken string
			}
			if err := xml.Unmarshal(u.want(200, "GET", "/?max-buckets=1"+query+token, nil, nil).body, &l); err != nil {
				t.Fatal(err)
			}
			names = append(names, l.Names...)
			if l.ContinuationToken == "" {
				return names
			}
			token = "&continuation-token=" + esc(l.ContinuationToken)
		}
	}
	for _, x := range []struct {
		u     *user
		query string
		want  []string
	}{{a, "&prefix=c-", []string{"c-1", "c-2", "c-3"}}, {u, "", []string{"c-1", "c-3"}}, {u, "&bucket-region=eu-west-1", nil}} {
		if got := list(x.u, x.query); !slices.Equal(got, x.want) {
			t.Errorf("%s: %v, want %v", x.query, got, x.want)
		}
	}
	a.fails(400, "InvalidArgument", "GET", "/?max-buckets=0", nil, nil)
}
