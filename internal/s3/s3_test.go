package s3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

func md5hex(b []byte) string { s := md5.Sum(b); return hex.EncodeToString(s[:]) }

func b64(name string, data []byte) string {
	h := newChecksum(name)
	h.Write(data)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// The examples in Amazon's documentation.
func TestVectors(t *testing.T) {
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	c := creds{"AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1"}
	key := c.derive("20130524")

	r, _ := http.NewRequest("GET", "http://examplebucket.s3.amazonaws.com/test.txt", nil)
	r.Header.Set("Range", "bytes=0-9")
	r.Header.Set("X-Amz-Date", "20130524T000000Z")
	r.Header.Set("X-Amz-Content-Sha256", emptySHA256)
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	sr, err := parseSignature(r, r.URL.Query(), at)
	if err != nil || !signed(key, stringToSign(r, r.URL.Query(), sr), sr.Signature) {
		t.Error("header signature", err)
	}
	r, _ = http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404", nil)
	sr, err = parseSignature(r, r.URL.Query(), at)
	if err != nil || !signed(key, stringToSign(r, r.URL.Query(), sr), sr.Signature) {
		t.Error("presigned", err)
	}

	data := bytes.Repeat([]byte("a"), 66560)
	for _, x := range []struct {
		payload, seed string
		sigs          [3]string
		end           string
	}{
		{streamingSigned, "4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9", [3]string{
			"ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648",
			"0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497",
			"b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9"}, "\r\n"},
		{streamingSignedT, "106e2a8a18243abcf37539882f36619c00e2dfc72633413f02d3b74544bfeb8e", [3]string{
			"b474d8862b1487a5145d686f57f013e54db672cee1c953b3010fb58501ef5aa2",
			"1c1344b170168f8e65b41376b44b20fe354e373826ccbbe2c1d40a8cae51e5c7",
			"2ca2aba2005185cf7159c6277faf83795951dd77a3a99e6e65d5c9f85863f992"},
			"x-amz-checksum-crc32c:sOO8/Q==\r\nx-amz-trailer-signature:d81f82fc3505edab99d459891051a732e8730629a2e4a59689829ca17fe2e435\r\n\r\n"},
	} {
		body := fmt.Sprintf("10000;chunk-signature=%s\r\n%s\r\n400;chunk-signature=%s\r\n%s\r\n0;chunk-signature=%s\r\n%s",
			x.sigs[0], data[:65536], x.sigs[1], data[65536:], x.sigs[2], x.end)
		sr := &sigRequest{Date: "20130524", Region: "us-east-1", Signature: x.seed, AmzDate: "20130524T000000Z", PayloadHash: x.payload}
		got, err := io.ReadAll(newChunkedReader(strings.NewReader(body), key, sr))
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s: %d bytes, %v", x.payload, len(got), err)
		}
	}
	if got := b64("crc32c", data); got != "sOO8/Q==" {
		t.Error("crc32c", got)
	}
	if h := newChecksum("crc64nvme"); true {
		io.WriteString(h, "123456789")
		if got := hex.EncodeToString(h.Sum(nil)); got != "ae8b14860a799888" {
			t.Error("crc64nvme", got)
		}
	}
}

func TestSignatures(t *testing.T) {
	g, a := setup(t)
	now := time.Now()
	a.want(200, "PUT", "/bkt/k", nil, []byte("hello"))
	try := func(name string, status int, code string, r *http.Request) {
		t.Helper()
		if x := send(r); x.err != nil || x.status != status || x.code() != code {
			t.Errorf("%s: %d %s %v, want %d %s", name, x.status, x.body, x.err, status, code)
		}
	}
	get := func() *http.Request { return g.request("GET", "/bkt/k", nil, nil) }
	sha := hexsum(nil)

	try("anonymous", 403, "AccessDenied", get())
	r := get()
	creds{a.key, "wrong", a.region}.sign(r, sha, now)
	try("wrong secret", 403, "SignatureDoesNotMatch", r)
	r = get()
	creds{"NOBODY", "x", a.region}.sign(r, sha, now)
	try("unknown key", 403, "InvalidAccessKeyId", r)
	for _, d := range []time.Duration{-16 * time.Minute, 16 * time.Minute} {
		r = get()
		a.sign(r, sha, now.Add(d))
		try("skewed", 403, "RequestTimeTooSkewed", r)
	}
	r = get()
	a.sign(r, sha, now)
	r.URL.Path = "/bkt/other"
	try("another path", 403, "SignatureDoesNotMatch", r)
	r = get()
	a.sign(r, sha, now)
	r.URL.RawQuery = "x-id=1"
	try("another query", 403, "SignatureDoesNotMatch", r)
	r = get()
	a.sign(r, sha, now)
	r.Method = "DELETE"
	try("another method", 403, "SignatureDoesNotMatch", r)
	r = get()
	a.sign(r, sha, now)
	r.Header.Set("X-Amz-Meta-A", "b")
	try("unsigned header", 403, "AccessDenied", r)
	r = get()
	r.Header.Set("Authorization", "AWS KEY:sig")
	try("version 2", 400, "AuthorizationHeaderMalformed", r)

	host := strings.TrimPrefix(g.http.URL, "http://")
	from := func(method, u string, body string, h ...string) *http.Request {
		r, err := http.NewRequest(method, u, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range h {
			k, v, _ := strings.Cut(x, ": ")
			r.Header.Set(k, v)
		}
		return r
	}
	try("presigned", 200, "", from("GET", a.presign("GET", host, "/bkt/k", nil, nil, now, 60), ""))
	try("presigned long ago", 403, "AccessDenied", from("GET", a.presign("GET", host, "/bkt/k", nil, nil, now.Add(-time.Hour), 60), ""))
	try("presigned an hour ago for two", 200, "", from("GET", a.presign("GET", host, "/bkt/k", nil, nil, now.Add(-time.Hour), 7200), ""))
	try("presigned for too long", 400, "AuthorizationQueryParametersError", from("GET", a.presign("GET", host, "/bkt/k", nil, nil, now, 604801), ""))
	try("presigned, changed", 403, "SignatureDoesNotMatch", from("GET", strings.Replace(a.presign("GET", host, "/bkt/k", nil, nil, now, 60), "/bkt/k", "/bkt/l", 1), ""))
	put := a.presign("PUT", host, "/bkt/pre", nil, nil, now, 60)
	try("presigned put", 200, "", from("PUT", put, "content"))
	a.has("/bkt/pre", []byte("content"))
	try("presigned put with a copy source", 403, "AccessDenied", from("PUT", put, "", "X-Amz-Copy-Source: /bkt/k"))
	a.has("/bkt/pre", []byte("content"))
	try("presigned put with metadata in the query", 200, "", from("PUT", a.presign("PUT", host, "/bkt/pre", url.Values{"x-amz-meta-color": {"red"}}, nil, now, 60), "2"))
	if x := a.has("/bkt/pre", []byte("2")); x.h.Get("X-Amz-Meta-Color") != "red" {
		t.Error("metadata of a presigned URL", x.h)
	}

	// Keys that need escaping.
	for _, k := range []string{"a b+c", "ä/ö", "q?x=y&z", "50%", "(1)*'!~", "a=b;c", "tab\tand\nline"} {
		a.want(200, "PUT", "/bkt/"+k+"?", nil, []byte(k))
		a.has("/bkt/"+k+"?", []byte(k))
	}
}

func TestRegion(t *testing.T) {
	g, a := setup(t)
	g.s.o.Region = "lan"
	x := a.want(400, "GET", "/bkt", nil, nil)
	if x.code() != "AuthorizationHeaderMalformed" || !bytes.Contains(x.body, []byte("<Region>lan</Region>")) {
		t.Fatalf("%s", x.body)
	}
	a.region = "lan"
	if x := a.want(200, "GET", "/bkt?location", nil, nil); !bytes.Contains(x.body, []byte(">lan</LocationConstraint>")) {
		t.Fatalf("%s", x.body)
	}
}

// The signing key is kept for 30 seconds at most, a missing user's for 3.
func TestKeyCache(t *testing.T) {
	g, a := setup(t)
	ahead := time.Duration(0)
	base := time.Now()
	g.s.now = func() time.Time { return base.Add(ahead) }
	asked := 0
	g.fail(func(what string) error {
		if what == "query:signing-key" {
			asked++
		}
		return nil
	})
	defer func() { g.fail(nil) }()
	u := &user{g, creds{"KEYBOB", "secret of bob", "us-east-1"}}
	u.fails(403, "InvalidAccessKeyId", "GET", "/", nil, nil)
	u.fails(403, "InvalidAccessKeyId", "GET", "/", nil, nil)
	if asked != 1 {
		t.Errorf("asked %d times for a missing user", asked)
	}
	g.user(meta.User{Name: "bob"})
	ahead += 4 * time.Second
	for range 5 {
		u.want(200, "GET", "/", nil, nil)
	}
	if asked != 2 {
		t.Errorf("asked %d times", asked)
	}
	// A new secret works at once, a removed user not after 30 seconds.
	if _, err := g.c.PutUser(t.Context(), meta.User{Name: "bob", Key: u.key}, "new"); err != nil {
		t.Fatal(err)
	}
	ahead += 4 * time.Second
	u.secret = "new"
	u.want(200, "GET", "/", nil, nil)
	if err := g.c.DeleteUser(t.Context(), u.key); err != nil {
		t.Fatal(err)
	}
	u.want(200, "GET", "/", nil, nil)
	ahead += 30 * time.Second
	u.fails(403, "InvalidAccessKeyId", "GET", "/", nil, nil)
	_ = a
}

func TestBodies(t *testing.T) {
	g, a := setup(t)
	now := time.Now()
	data := random(3*cs + 777)
	n := 0
	// put sends data in one of the ways SDKs do. change alters what is sent.
	put := func(payload, trailer string, change func(r *http.Request, b []byte) []byte) answer {
		n++
		r := g.request("PUT", fmt.Sprintf("/bkt/k%d", n), nil, nil)
		enc := data
		if strings.HasPrefix(payload, "STREAMING") {
			r.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(len(data)))
			r.Header.Set("Content-Encoding", "aws-chunked")
			if trailer != "" {
				name, _, _ := strings.Cut(trailer, ":")
				r.Header.Set("X-Amz-Trailer", name)
			}
			seed := a.sign(r, payload, now)
			if payload == streamingUnsignT {
				seed = ""
			}
			enc = a.chunked(data, 65536, seed, trailer, now)
		} else {
			a.sign(r, payload, now)
		}
		if change != nil {
			enc = change(r, bytes.Clone(enc))
		}
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(enc)), int64(len(enc))
		return send(r)
	}
	sums := []string{"crc32", "crc32c", "crc64nvme", "sha1", "sha256"}
	flip := func(_ *http.Request, b []byte) []byte { b[len(b)/2] ^= 1; return b }
	check := func(name string, x answer, status int, code string) {
		t.Helper()
		if x.err != nil || x.status != status || x.code() != code {
			t.Errorf("%s: %d %s %v, want %d %s", name, x.status, x.body, x.err, status, code)
		}
		if status == 200 {
			if y := a.has(fmt.Sprintf("/bkt/k%d", n), data); y.h.Get("Content-Encoding") != "" || y.h.Get("Etag") != quote(md5hex(data)) {
				t.Errorf("%s: headers %v", name, y.h)
			}
		} else if y := a.do("HEAD", fmt.Sprintf("/bkt/k%d", n), nil, nil); y.status != 404 {
			t.Errorf("%s: it can be seen", name)
		}
	}
	check("signed", put(hexsum(data), "", nil), 200, "")
	check("signed, tampered", put(hexsum(data), "", flip), 400, "XAmzContentSHA256Mismatch")
	check("not a hash", put("abc", "", nil), 400, "InvalidArgument")
	check("unsigned", put(unsignedPayload, "", nil), 200, "")
	check("streaming", put(streamingSigned, "", nil), 200, "")
	check("streaming, tampered", put(streamingSigned, "", flip), 403, "SignatureDoesNotMatch")
	for _, s := range sums {
		tr := checksumPrefix + s + ":" + b64(s, data)
		check("signed trailer "+s, put(streamingSignedT, tr, nil), 200, "")
		check("signed trailer, tampered "+s, put(streamingSignedT, tr, flip), 403, "SignatureDoesNotMatch")
		check("unsigned trailer "+s, put(streamingUnsignT, tr, nil), 200, "")
		check("unsigned trailer, tampered "+s, put(streamingUnsignT, tr, flip), 400, "BadDigest")
	}
	tr := checksumPrefix + "crc32:" + b64("crc32", data)
	check("trailer changed", put(streamingSignedT, tr, func(_ *http.Request, b []byte) []byte {
		return bytes.Replace(b, []byte(tr), []byte(checksumPrefix+"crc32:AAAAAA=="), 1)
	}), 403, "SignatureDoesNotMatch")
	check("trailer missing", put(streamingUnsignT, tr, func(_ *http.Request, b []byte) []byte {
		return bytes.Replace(b, []byte(tr+"\r\n"), nil, 1)
	}), 400, "MalformedTrailerError")
	for name, payload := range map[string]string{"signed": streamingSigned, "unsigned": streamingUnsignT} {
		check(name+" chunks cut off between two", put(payload, "", func(_ *http.Request, b []byte) []byte {
			at := 65536 + 6
			if payload == streamingSigned {
				at = 65536 + 85 + 2 + 5
			}
			return b[:at+bytes.IndexByte(b[at:], '\n')+1]
		}), 400, "IncompleteBody")
	}

	// Checksums and MD5 in headers.
	for i, h := range []string{"Content-MD5: " + base64.StdEncoding.EncodeToString(func() []byte { s := md5.Sum(data); return s[:] }()),
		"x-amz-checksum-crc32: " + b64("crc32", data), "x-amz-checksum-sha256: " + b64("sha256", data)} {
		k := fmt.Sprintf("/bkt/h%d", i)
		a.want(200, "PUT", k, []string{h}, data)
		a.fails(400, "BadDigest", "PUT", k+"x", []string{h}, data[1:])
		a.want(404, "HEAD", k+"x", nil, nil)
	}

	// Requests whose body is XML are checked before anything is done.
	r := g.request("POST", "/bkt?delete", nil, []byte("<Delete><Object><Key>k1</Key></Object></Delete>"))
	a.sign(r, hexsum([]byte("<Delete><Object><Key>k9</Key></Object></Delete>")), now)
	if x := send(r); x.code() != "XAmzContentSHA256Mismatch" {
		t.Errorf("%s", x.body)
	}
	a.has("/bkt/k1", data)

	// A client that leaves in the middle.
	for _, size := range []int{100, 40 * cs} {
		r = g.request("PUT", "/bkt/cut", nil, nil)
		a.sign(r, unsignedPayload, now)
		conn, err := net.Dial("tcp", r.Host)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "PUT /bkt/cut HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n", r.Host, size+10)
		r.Header.Write(conn)
		io.WriteString(conn, "\r\n")
		conn.Write(random(size))
		conn.(*net.TCPConn).CloseWrite()
		if resp, err := http.ReadResponse(bufio.NewReader(conn), nil); err == nil && resp.StatusCode != 400 {
			t.Error("cut off:", resp.Status)
		}
		conn.Close()
		a.want(404, "HEAD", "/bkt/cut", nil, nil)
	}
	g.nothingBuilding(0)
}

// nothingBuilding checks that all that was built was named or discarded, but
// for the parts of uploads.
func (g *rig) nothingBuilding(parts int) {
	g.t.Helper()
	var n int
	for range 100 { // a request that was cut off cleans up after the client left
		n = 0
		g.cluster.State.View(func(v *meta.View) error {
			top := v.Info().NextIno
			for ino := uint64(1); ino <= top; ino++ {
				if i, err := v.Inode(ino); err == nil && i.Unlinked == meta.Building {
					n++
				}
			}
			return nil
		})
		if n == parts {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	g.t.Errorf("%d files are still being built, want %d", n, parts)
}

func TestAccess(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/other", nil, nil)
	a.want(200, "PUT", "/bkt/k", nil, []byte("x"))
	a.want(200, "PUT", "/other/k", nil, []byte("secret"))
	// What they may mount counts for nothing here.
	mounts := []meta.Grant{{Bucket: "*", Write: true}}
	rd := g.user(meta.User{Name: "reader", Grants: []meta.Grant{{Bucket: "bkt"}}, Mounts: mounts})
	wr := g.user(meta.User{Name: "writer", Grants: []meta.Grant{{Bucket: "bkt", Write: true}}, Mounts: mounts})
	start := func(u *user, key string) string {
		x := u.want(200, "POST", "/bkt/"+key+"?uploads=", nil, nil)
		_, s, _ := strings.Cut(string(x.body), "<UploadId>")
		return s[:strings.Index(s, "<")]
	}
	id := start(wr, "up")

	for _, u := range []*user{rd, wr} {
		x := u.want(200, "GET", "/", nil, nil)
		if s := string(x.body); !strings.Contains(s, "<Name>bkt</Name>") || strings.Contains(s, "other") {
			t.Errorf("buckets: %s", s)
		}
		u.has("/bkt/k", []byte("x"))
		for _, target := range []string{"/other", "/other/k", "/other?location", "/other?uploads", "/missing", "/missing/k"} {
			u.fails(403, "AccessDenied", "GET", target, nil, nil)
		}
		u.fails(403, "AccessDenied", "PUT", "/new", nil, nil)
		u.fails(403, "AccessDenied", "PUT", "/other", nil, nil)
		u.fails(409, "BucketAlreadyOwnedByYou", "PUT", "/bkt", nil, nil)
		u.fails(403, "AccessDenied", "DELETE", "/bkt", nil, nil)
		u.fails(403, "AccessDenied", "PUT", "/other/k", nil, nil)
		u.fails(403, "AccessDenied", "DELETE", "/other/k", nil, nil)
	}
	del := []byte("<Delete><Object><Key>k</Key></Object></Delete>")
	rd.fails(403, "AccessDenied", "PUT", "/bkt/k", nil, []byte("y"))
	rd.fails(403, "AccessDenied", "DELETE", "/bkt/k", nil, nil)
	rd.fails(403, "AccessDenied", "POST", "/bkt?delete=", nil, del)
	rd.fails(403, "AccessDenied", "POST", "/bkt/x?uploads=", nil, nil)
	rd.fails(403, "AccessDenied", "PUT", "/bkt/up?partNumber=1&uploadId="+id, nil, []byte("p"))
	rd.fails(403, "AccessDenied", "DELETE", "/bkt/up?uploadId="+id, nil, nil)
	rd.fails(403, "AccessDenied", "PUT", "/bkt/c", []string{"X-Amz-Copy-Source: /bkt/k"}, nil)
	wr.fails(403, "AccessDenied", "PUT", "/bkt/c", []string{"X-Amz-Copy-Source: /other/k"}, nil)
	wr.fails(403, "AccessDenied", "PUT", "/bkt/up?partNumber=1&uploadId="+id, []string{"X-Amz-Copy-Source: other/k"}, nil)
	// An upload's id is only good for its own bucket and key.
	ow := g.user(meta.User{Name: "elsewhere", Grants: []meta.Grant{{Bucket: "other", Write: true}}})
	ow.fails(404, "NoSuchUpload", "PUT", "/other/up?partNumber=1&uploadId="+id, nil, []byte("p"))
	ow.fails(404, "NoSuchUpload", "GET", "/other/up?uploadId="+id, nil, nil)
	ow.fails(404, "NoSuchUpload", "DELETE", "/other/up?uploadId="+id, nil, nil)
	wr.fails(404, "NoSuchUpload", "DELETE", "/bkt/up2?uploadId="+id, nil, nil)
	wr.want(204, "DELETE", "/bkt/up?uploadId="+id, nil, nil)
	a.has("/bkt/k", []byte("x"))
}

func TestBuckets(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/three", []string{"X-SennitFS-Copies: 3"}, []byte("<CreateBucketConfiguration><LocationConstraint>x</LocationConstraint></CreateBucketConfiguration>"))
	a.want(200, "PUT", "/strict", []string{"X-SennitFS-Copies: 3", "X-SennitFS-Write-Copies: 3"}, nil)
	for name, writes := range map[string]int{"three": 2, "strict": 3} {
		if b, err := g.c.Bucket(t.Context(), name); err != nil || b.Copies != 3 || b.Writes() != writes {
			t.Errorf("%s: %+v %v", name, b, err)
		}
	}
	for _, w := range []string{"0", "4", "x"} {
		a.fails(400, "InvalidArgument", "PUT", "/four", []string{"X-SennitFS-Copies: 3", "X-SennitFS-Write-Copies: " + w}, nil)
	}
	for name, copies := range map[string]int{"bkt": 2, "three": 3} {
		b, err := g.c.Bucket(t.Context(), name)
		if err != nil || b.Copies != copies {
			t.Errorf("%s: %+v %v", name, b, err)
		}
	}
	a.fails(400, "InvalidArgument", "PUT", "/four", []string{"X-SennitFS-Copies: 0"}, nil)
	a.fails(400, "InvalidArgument", "PUT", "/four", []string{"X-SennitFS-Copies: 2 ssd"}, nil) // no such tag
	a.fails(409, "BucketAlreadyOwnedByYou", "PUT", "/bkt", nil, nil)
	a.fails(400, "InvalidBucketName", "PUT", "/B_", nil, nil)
	a.want(200, "HEAD", "/bkt", nil, nil)
	a.want(404, "HEAD", "/nope", nil, nil)
	a.fails(404, "NoSuchBucket", "GET", "/nope", nil, nil)
	a.fails(404, "NoSuchBucket", "PUT", "/nope/k", nil, []byte("x"))
	a.want(200, "GET", "/bkt?location", nil, nil)
	a.want(200, "GET", "/bkt?versioning", nil, nil)
	for _, x := range []string{"cors NoSuchCORSConfiguration", "tagging NoSuchTagSet", "encryption ServerSideEncryptionConfigurationNotFoundError"} {
		what, code, _ := strings.Cut(x, " ")
		a.fails(404, code, "GET", "/bkt?"+what, nil, nil)
		a.fails(404, "NoSuchBucket", "GET", "/nope?"+what, nil, nil)
	}
	a.want(200, "PUT", "/bkt/d/k", nil, []byte("x"))
	a.fails(409, "BucketNotEmpty", "DELETE", "/bkt", nil, nil)
	a.want(204, "DELETE", "/bkt/d/k", nil, nil)
	// What isn't supported is refused and not taken for something else.
	for _, x := range []string{"POST /bkt?lifecycle", "POST /bkt?policy", "GET /bkt?policyStatus", "DELETE /bkt?acl", "POST /bkt?versions", "POST /bkt/k?tagging", "DELETE /bkt/k?retention", "PUT /bkt/k?versionId=null", "PUT /bkt?cors", "PUT /bkt?encryption", "POST /bkt/k?restore", "POST /bkt/k", "PUT /bkt/k?append", "PATCH /bkt/k", "POST /", "GET /bkt?delimiter=x"} {
		m, target, _ := strings.Cut(x, " ")
		a.fails(501, "NotImplemented", m, target, nil, nil)
	}
	for _, h := range []string{"X-Amz-Server-Side-Encryption: AES256", "If-None-Match: \"x\""} {
		a.fails(501, "NotImplemented", "PUT", "/bkt/k", []string{h}, []byte("x"))
	}
	a.want(404, "HEAD", "/bkt/k", nil, nil)
	a.want(204, "DELETE", "/bkt", nil, nil)
	a.fails(404, "NoSuchBucket", "GET", "/bkt", nil, nil)
}

func TestObjects(t *testing.T) {
	g, a := setup(t)
	for _, size := range []int{0, 1, cs - 1, cs, cs + 1, 20*cs + 5} {
		data := random(size)
		x := a.want(200, "PUT", "/bkt/dir/k", []string{"Content-Type: text/x"}, data)
		if x.h.Get("Etag") != quote(md5hex(data)) {
			t.Error("etag", x.h)
		}
		x = a.has("/bkt/dir/k", data)
		if x.h.Get("Content-Type") != "text/x" || x.h.Get("Content-Length") != strconv.Itoa(size) {
			t.Error(x.h)
		}
		if x = a.want(200, "HEAD", "/bkt/dir/k", nil, nil); x.h.Get("Content-Length") != strconv.Itoa(size) {
			t.Error(x.h)
		}
		for range 20 {
			if size == 0 {
				break
			}
			from := rand.IntN(size)
			to := from + rand.IntN(size-from)
			for h, w := range map[string][]byte{fmt.Sprintf("%d-%d", from, to): data[from : to+1], fmt.Sprintf("%d-", from): data[from:],
				fmt.Sprintf("-%d", from+1): data[size-from-1:], fmt.Sprintf("%d-%d", from, size+100): data[from:]} {
				x := a.want(206, "GET", "/bkt/dir/k", []string{"Range: bytes=" + h}, nil)
				if !bytes.Equal(x.body, w) || !strings.HasSuffix(x.h.Get("Content-Range"), fmt.Sprintf("/%d", size)) {
					t.Fatalf("range %s of %d: %d bytes, %v", h, size, len(x.body), x.h)
				}
			}
		}
		x = a.want(416, "GET", "/bkt/dir/k", []string{fmt.Sprintf("Range: bytes=%d-", size)}, nil)
		if x.code() != "InvalidRange" || x.h.Get("Content-Range") != fmt.Sprintf("bytes */%d", size) {
			t.Errorf("%s %v", x.body, x.h)
		}
		a.want(200, "GET", "/bkt/dir/k", []string{"Range: bytes=0-1,4-5"}, nil)
		a.want(200, "GET", "/bkt/dir/k", []string{"Range: bytes=5-2"}, nil)
		a.want(200, "GET", "/bkt/dir/k", []string{"Range: bytes=0-0", `If-Range: "x"`}, nil)
	}
	if x := a.want(200, "GET", "/bkt/dir/k?response-content-type=a/b&response-content-disposition=attachment", nil, nil); x.h.Get("Content-Type") != "a/b" || x.h.Get("Content-Disposition") != "attachment" {
		t.Error(x.h)
	}

	// Keys that don't fit in folders.
	for _, k := range []string{"/x", "a//b", "a/./b", "../x", "a/" + strings.Repeat("n", 256)} {
		a.fails(400, "InvalidArgument", "PUT", "/bkt/"+k, nil, []byte("x"))
		a.want(404, "GET", "/bkt/"+k, nil, nil)
	}
	a.fails(400, "KeyTooLongError", "PUT", "/bkt/"+strings.Repeat("a/", 600)+"x", nil, []byte("x"))
	a.fails(409, "KeyConflict", "PUT", "/bkt/dir", nil, []byte("x"))
	a.fails(409, "KeyConflict", "PUT", "/bkt/dir/k/x", nil, []byte("x"))
	a.fails(404, "NoSuchKey", "GET", "/bkt/dir", nil, nil)
	g.nothingBuilding(0)

	// Folders as objects.
	a.fails(404, "NoSuchKey", "GET", "/bkt/dir/", nil, nil)
	a.want(200, "PUT", "/bkt/empty/", nil, nil)
	a.has("/bkt/empty/", nil)
	a.fails(400, "InvalidArgument", "PUT", "/bkt/empty/", nil, []byte("x"))
	a.want(204, "DELETE", "/bkt/empty/", nil, nil)
	a.want(404, "HEAD", "/bkt/empty/", nil, nil)

	a.want(204, "DELETE", "/bkt/dir/k", nil, nil)
	a.want(204, "DELETE", "/bkt/dir/k", nil, nil)
	for i := range 40 {
		a.want(200, "PUT", fmt.Sprintf("/bkt/m/%d", i), nil, []byte("x"))
	}
	body := "<Delete>"
	for i := range 41 {
		body += fmt.Sprintf("<Object><Key>m/%d</Key></Object>", i)
	}
	x := a.want(200, "POST", "/bkt?delete", nil, []byte(body+"<Object><Key>a//b</Key></Object></Delete>"))
	if strings.Count(string(x.body), "<Deleted>") != 41 || strings.Count(string(x.body), "<Error>") != 1 {
		t.Errorf("%s", x.body)
	}
	if x := a.want(200, "GET", "/bkt", nil, nil); bytes.Contains(x.body, []byte("<Key>")) {
		t.Errorf("%s", x.body)
	}
	a.want(204, "DELETE", "/bkt", nil, nil)
}

func TestConditions(t *testing.T) {
	_, a := setup(t)
	tag := a.want(200, "PUT", "/bkt/k", []string{"X-Amz-Meta-Mtime: 1700000000.5"}, []byte("one")).h.Get("Etag")
	at := time.Unix(1700000000, 0).UTC()
	before, same, after := at.Add(-time.Second).Format(http.TimeFormat), at.Format(http.TimeFormat), at.Add(time.Second).Format(http.TimeFormat)
	for _, x := range []struct {
		status int
		h      []string
	}{
		{200, []string{"If-Match: " + tag}}, {200, []string{"If-Match: *"}}, {412, []string{`If-Match: "x"`}}, {200, []string{`If-Match: "x", ` + tag}},
		{304, []string{"If-None-Match: " + tag}}, {304, []string{"If-None-Match: *"}}, {200, []string{`If-None-Match: "x"`}},
		{304, []string{"If-Modified-Since: " + same}}, {304, []string{"If-Modified-Since: " + after}}, {200, []string{"If-Modified-Since: " + before}},
		{200, []string{"If-Unmodified-Since: " + same}}, {412, []string{"If-Unmodified-Since: " + before}},
		{200, []string{"If-Match: " + tag, "If-Unmodified-Since: " + before}}, {200, []string{`If-None-Match: "x"`, "If-Modified-Since: " + after}},
	} {
		for _, m := range []string{"GET", "HEAD"} {
			if y := a.do(m, "/bkt/k", x.h, nil); y.status != x.status {
				t.Errorf("%s %v: %d, want %d", m, x.h, y.status, x.status)
			}
		}
	}
	a.fails(412, "PreconditionFailed", "PUT", "/bkt/k", []string{"If-None-Match: *"}, []byte("x"))
	a.fails(412, "PreconditionFailed", "PUT", "/bkt/k", []string{"If-None-Match: *", "Expect: 100-continue"}, []byte("x"))
	a.fails(412, "PreconditionFailed", "PUT", "/bkt/k", []string{`If-Match: "x"`}, []byte("x"))
	a.fails(404, "NoSuchKey", "PUT", "/bkt/none", []string{"If-Match: " + tag}, []byte("x"))
	a.has("/bkt/k", []byte("one"))
	tag2 := a.want(200, "PUT", "/bkt/k", []string{"If-Match: " + tag}, []byte("two")).h.Get("Etag")
	a.fails(412, "PreconditionFailed", "DELETE", "/bkt/k", []string{"If-Match: " + tag}, nil)
	a.want(204, "DELETE", "/bkt/k", []string{"If-Match: " + tag2}, nil)
	a.want(200, "PUT", "/bkt/k", []string{"If-None-Match: *"}, []byte("three"))

	// Exactly one of many wins, with small and with large ones.
	for _, size := range []int{10, 17 * cs} {
		for _, first := range []bool{true, false} {
			k := fmt.Sprintf("/bkt/race%d", size)
			h := "If-None-Match: *"
			if !first {
				h = "If-Match: " + a.want(200, "HEAD", k, nil, nil).h.Get("Etag")
			}
			var won atomic.Int32
			var winner []byte
			var wg sync.WaitGroup
			for range 32 {
				wg.Go(func() {
					data := random(size)
					switch x := a.do("PUT", k, []string{h}, data); x.status {
					case 200:
						won.Add(1)
						winner = data
					case 412:
					default:
						t.Errorf("%d %s %v", x.status, x.body, x.err)
					}
				})
			}
			wg.Wait()
			if won.Load() != 1 {
				t.Fatalf("%d won", won.Load())
			}
			a.has(k, winner)
		}
	}
	a.nothingBuilding(0)
}

func TestMetadata(t *testing.T) {
	g, a := setup(t)
	x := a.want(200, "PUT", "/bkt/plain", nil, []byte("x"))
	x = a.want(200, "HEAD", "/bkt/plain", nil, nil)
	for k, v := range map[string]string{"Uid": "0", "Gid": "0", "Mode": "0100644"} {
		if x.h.Get("X-Amz-Meta-"+k) != v {
			t.Errorf("%s: %v", k, x.h)
		}
	}
	h := []string{"X-Amz-Meta-Uid: 7", "X-Amz-Meta-Gid: 8", "X-Amz-Meta-Mode: 100640", "X-Amz-Meta-Mtime: 1600000000.123456789", "X-Amz-Meta-Color: r\u00e9d",
		"Cache-Control: no-cache", "Content-Encoding: gzip,aws-chunked", "Content-Type: a/b"}
	shown := func(key string) {
		t.Helper()
		x := a.want(200, "HEAD", key, nil, nil)
		for k, v := range map[string]string{"X-Amz-Meta-Uid": "7", "X-Amz-Meta-Gid": "8", "X-Amz-Meta-Mode": "0100640", "X-Amz-Meta-Mtime": "1600000000.123456789",
			"X-Amz-Meta-Color": "r\u00e9d", "Cache-Control": "no-cache", "Content-Encoding": "gzip", "Content-Type": "a/b", "Last-Modified": "Sun, 13 Sep 2020 12:26:40 GMT"} {
			if x.h.Get(k) != v {
				t.Errorf("%s: %s is %q, want %q", key, k, x.h.Get(k), v)
			}
		}
	}
	a.want(200, "PUT", "/bkt/k", h, random(2*cs))
	shown("/bkt/k")
	i, err := g.c.Path(t.Context(), "bkt", "k")
	if err != nil || i.UID != 7 || i.GID != 8 || i.Mode != 0640 || i.Mtime != 1600000000123456789 || i.Meta["color"] != "r\u00e9d" || i.Meta["uid"] != "" {
		t.Errorf("%+v %v", i, err)
	}
	a.want(200, "PUT", "/bkt/copy", []string{"X-Amz-Copy-Source: bkt/k"}, nil)
	shown("/bkt/copy")
	id := a.start("/bkt/multi", h...)
	a.complete("/bkt/multi", id, a.part("/bkt/multi", id, 1, []byte("z")))
	shown("/bkt/multi")

	// Changed over NFS, it shows over S3.
	mode, uid := uint32(0600), uint32(99)
	if _, err := g.c.SetAttr(t.Context(), &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Mode: &mode, UID: &uid}}); err != nil {
		t.Fatal(err)
	}
	if x := a.want(200, "HEAD", "/bkt/k", nil, nil); x.h.Get("X-Amz-Meta-Mode") != "0100600" || x.h.Get("X-Amz-Meta-Uid") != "99" {
		t.Error(x.h)
	}
	// Replaced without attributes, it keeps its owner and mode.
	a.want(200, "PUT", "/bkt/k", nil, []byte("new"))
	if x := a.want(200, "HEAD", "/bkt/k", nil, nil); x.h.Get("X-Amz-Meta-Mode") != "0100600" || x.h.Get("X-Amz-Meta-Uid") != "99" || x.h.Get("X-Amz-Meta-Color") != "" {
		t.Error(x.h)
	}

	for v, want := range map[string]int{"0644": 0644, "644": 0644, "100755": 0755, "0100755": 0755, "33188": 0644, "33206": 0666, "16877": 0755, "040755": 0755, "2755": 02755,
		"0": 0, "x": -1, "-1": -1, "120777": -1, "9": -1, "": -1} {
		if m, ok := parseMode(v); ok != (want >= 0) || ok && int(*m) != want {
			t.Errorf("mode %q: %v", v, ok)
		}
	}
	for v, want := range map[string]string{"1": "1", "1.5": "1.5", "1.000000001": "1.000000001", "1.0000000019": "1.000000001", "-1.5": "-1.5", "0": "0", "2020-09-13T12:26:40.5Z": "1600000000.5",
		"2020-09-13T14:26:40+02:00": "1600000000", "x": "", "": "", "1.x": "", "99999999999": "", "1e5": "", "--1": ""} {
		if ns, ok := parseTime(v); ok != (want != "") || ok && formatTime(*ns) != want {
			t.Errorf("mtime %q: %v", v, ok)
		}
	}
	a.fails(400, "InvalidArgument", "PUT", "/bkt/k", []string{"X-Amz-Meta-Uid: joe"}, []byte("x"))
	a.fails(400, "InvalidArgument", "POST", "/bkt/k?uploads", []string{"X-Amz-Meta-Mode: rw"}, nil)
	a.fails(400, "MetadataTooLarge", "PUT", "/bkt/k", []string{"X-Amz-Meta-A: " + strings.Repeat("x", 2048)}, []byte("x"))
	a.want(200, "PUT", "/bkt/k", []string{"X-Amz-Meta-A: " + strings.Repeat("x", 2040)}, []byte("x"))
}

func TestCopy(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/ckt", []string{"X-SennitFS-Copies: 3", "X-SennitFS-Write-Copies: 3"}, nil)
	data := random(5*cs + 3)
	tag := a.want(200, "PUT", "/bkt/a b/ä", []string{"X-Amz-Meta-X: 1", "Content-Type: t/x"}, data).h.Get("Etag")
	src := "X-Amz-Copy-Source: /bkt/a%20b/%C3%A4"
	stored := g.cluster.Stored("s1") + g.cluster.Stored("s2") + g.cluster.Stored("s3")
	a.want(200, "PUT", "/bkt/copy", []string{src}, nil)
	if n := g.cluster.Stored("s1") + g.cluster.Stored("s2") + g.cluster.Stored("s3"); n != stored {
		t.Errorf("a copy stored %d chunks", n-stored)
	}
	a.want(200, "PUT", "/ckt/copy", []string{src}, nil) // wants more copies than there are
	for _, k := range []string{"/bkt/copy", "/ckt/copy"} {
		if x := a.has(k, data); x.h.Get("Etag") != tag || x.h.Get("X-Amz-Meta-X") != "1" || x.h.Get("Content-Type") != "t/x" {
			t.Errorf("%s: %v", k, x.h)
		}
	}
	a.want(200, "PUT", "/bkt/copy", []string{src, "X-Amz-Metadata-Directive: REPLACE", "X-Amz-Meta-Y: 2"}, nil)
	if x := a.has("/bkt/copy", data); x.h.Get("X-Amz-Meta-X") != "" || x.h.Get("X-Amz-Meta-Y") != "2" || x.h.Get("Content-Type") != defaultType {
		t.Error(x.h)
	}
	// Onto itself.
	i, _ := g.c.Path(t.Context(), "bkt", "copy")
	self := "X-Amz-Copy-Source: bkt/copy"
	a.fails(400, "InvalidRequest", "PUT", "/bkt/copy", []string{self}, nil)
	a.want(200, "PUT", "/bkt/copy", []string{self, "X-Amz-Metadata-Directive: REPLACE", "X-Amz-Meta-Mtime: 1234567890"}, nil)
	if x := a.has("/bkt/copy", data); x.h.Get("X-Amz-Meta-Y") != "" || x.h.Get("X-Amz-Meta-Mtime") != "1234567890" || x.h.Get("Etag") != tag {
		t.Error(x.h)
	}
	i, _ = g.c.Path(t.Context(), "bkt", "copy")
	a.want(200, "PUT", "/bkt/copy", []string{self, "X-Amz-Metadata-Directive: REPLACE", "X-Amz-Meta-Z: 3"}, nil)
	if j, err := g.c.Path(t.Context(), "bkt", "copy"); err != nil || j.Ino != i.Ino || j.Meta["z"] != "3" {
		t.Errorf("%+v %v", j, err)
	}
	for h, status := range map[string]int{"X-Amz-Copy-Source-If-Match: " + tag: 200, `X-Amz-Copy-Source-If-Match: "x"`: 412, "X-Amz-Copy-Source-If-None-Match: " + tag: 412, "If-None-Match: *": 412} {
		if x := a.do("PUT", "/bkt/copy", []string{src, h}, nil); x.status != status {
			t.Errorf("%s: %d %s", h, x.status, x.body)
		}
	}
	a.fails(404, "NoSuchKey", "PUT", "/bkt/x", []string{"X-Amz-Copy-Source: bkt/none"}, nil)
	a.fails(400, "InvalidArgument", "PUT", "/bkt/x", []string{"X-Amz-Copy-Source: bkt"}, nil)

	// A file written over NFS has no MD5, and its copy no wrong one.
	i, _ = g.c.Path(t.Context(), "bkt", "copy")
	if _, err := g.c.WriteAt(t.Context(), i.Ino, []client.Span{{Off: 5, Data: []byte("changed")}}, 0); err != nil {
		t.Fatal(err)
	}
	copy(data[5:], "changed")
	x := a.has("/bkt/copy", data)
	a.want(200, "PUT", "/bkt/copy2", []string{self}, nil)
	if y := a.has("/bkt/copy2", data); x.h.Get("Etag") == tag || y.h.Get("Etag") == tag || !strings.Contains(y.h.Get("Etag"), "-") {
		t.Error(x.h, y.h)
	}
	g.nothingBuilding(0)
}

// Copies made while the source is being replaced are of one version, with its ETag.
func TestCopyWhileReplaced(t *testing.T) {
	g, a := setup(t)
	versions := [][]byte{random(3*cs + 1), random(3*cs + 1), random(3*cs + 1)}
	a.want(200, "PUT", "/bkt/src", nil, versions[0])
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for n := 0; ctx.Err() == nil; n++ {
				a.do("PUT", "/bkt/src", nil, versions[n%3])
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	for w := range 4 {
		wg.Go(func() {
			for ctx.Err() == nil {
				k := fmt.Sprintf("/bkt/dst%d", w)
				if x := a.do("PUT", k, []string{"X-Amz-Copy-Source: bkt/src"}, nil); x.status != 200 {
					if x.status < 500 {
						t.Errorf("%d %s", x.status, x.body)
					}
					continue
				}
				x := a.do("GET", k, nil, nil)
				if x.status != 200 || x.h.Get("Etag") != quote(md5hex(x.body)) {
					t.Errorf("a copy of mixed content: %d", x.status)
				}
				x = a.do("GET", "/bkt/src", nil, nil)
				if x.err == nil && x.status == 200 && x.h.Get("Etag") != quote(md5hex(x.body)) {
					t.Error("mixed content")
				}
			}
		})
	}
	wg.Wait()
	g.nothingBuilding(0)
}

func (u *user) start(target string, headers ...string) string {
	u.t.Helper()
	x := u.want(200, "POST", target+"?uploads", headers, nil)
	var out struct{ UploadId string }
	if err := xml.Unmarshal(x.body, &out); err != nil || out.UploadId == "" {
		u.t.Fatalf("%s %v", x.body, err)
	}
	return out.UploadId
}

func (u *user) part(target, id string, n int, data []byte) completed {
	u.t.Helper()
	x := u.want(200, "PUT", fmt.Sprintf("%s?partNumber=%d&uploadId=%s", target, n, id), nil, data)
	return completed{n, x.h.Get("Etag")}
}

func partsXML(parts ...completed) []byte {
	s := "<CompleteMultipartUpload>"
	for _, p := range parts {
		s += fmt.Sprintf("<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", p.PartNumber, strings.ReplaceAll(p.ETag, `"`, "&quot;"))
	}
	return []byte(s + "</CompleteMultipartUpload>")
}

func (u *user) complete(target, id string, parts ...completed) answer {
	u.t.Helper()
	return u.want(200, "POST", target+"?uploadId="+id, nil, partsXML(parts...))
}

func TestMultipart(t *testing.T) {
	g, a := setup(t)
	for n, sizes := range [][]int{{3 * cs, 3 * cs, 10}, {3*cs + 1, 17, 2 * cs}, {5}, {0}, {20 * cs, 20 * cs}} {
		k := fmt.Sprintf("/bkt/m%d", n)
		id := a.start(k)
		all := make([][]byte, len(sizes))
		parts := make([]completed, len(sizes))
		var wg sync.WaitGroup
		for i, size := range sizes {
			wg.Go(func() {
				all[i] = random(size)
				a.part(k, id, (i+1)*10, random(9)) // replaced
				parts[i] = a.part(k, id, (i+1)*10, all[i])
			})
		}
		wg.Wait()
		a.want(404, "HEAD", k, nil, nil)
		x := a.complete(k, id, parts...)
		data := slices.Concat(all...)
		var sums []byte
		for _, d := range all {
			s := md5.Sum(d)
			sums = append(sums, s[:]...)
		}
		tag := fmt.Sprintf(`"%s-%d"`, md5hex(sums), len(sizes))
		if y := a.has(k, data); y.h.Get("Etag") != tag || !strings.Contains(string(x.body), tag[1:len(tag)-1]) {
			t.Errorf("etag %v, want %s; %s", y.h, tag, x.body)
		}
		a.complete(k, id, parts...) // again, as after a lost answer
		a.fails(404, "NoSuchUpload", "GET", k+"?uploadId="+id, nil, nil)
	}
	g.nothingBuilding(0)

	id := a.start("/bkt/z")
	p1, p2, p3 := a.part("/bkt/z", id, 1, []byte("one")), a.part("/bkt/z", id, 2, []byte("two")), a.part("/bkt/z", id, 3, []byte("three"))
	try := func(code string, status int, h []string, parts ...completed) {
		t.Helper()
		a.fails(status, code, "POST", "/bkt/z?uploadId="+id, h, partsXML(parts...))
	}
	try("InvalidPartOrder", 400, nil, p2, p1)
	try("InvalidPartOrder", 400, nil, p1, p1)
	try("InvalidPart", 400, nil, p1, completed{2, p1.ETag})
	try("InvalidPart", 400, nil, p1, completed{4, p1.ETag})
	try("MalformedXML", 400, nil)
	try("BadDigest", 400, []string{"X-Amz-Checksum-Type: FULL_OBJECT", "X-Amz-Checksum-Crc32: " + b64("crc32", []byte("x"))}, p1, p2)
	try("InvalidRequest", 400, []string{"X-Amz-Mp-Object-Size: 7"}, p1, p2)
	a.fails(400, "InvalidArgument", "PUT", "/bkt/z?partNumber=0&uploadId="+id, nil, []byte("x"))
	a.fails(400, "InvalidArgument", "PUT", "/bkt/z?partNumber=10001&uploadId="+id, nil, []byte("x"))
	x := a.want(200, "GET", "/bkt/z?max-parts=2&uploadId="+id, nil, nil)
	if s := string(x.body); strings.Count(s, "<Part>") != 2 || !strings.Contains(s, "<IsTruncated>true") || !strings.Contains(s, "<NextPartNumberMarker>2<") {
		t.Error(s)
	}
	x = a.want(200, "GET", "/bkt/z?part-number-marker=2&uploadId="+id, nil, nil)
	if s := string(x.body); strings.Count(s, "<Part>") != 1 || !strings.Contains(s, "<IsTruncated>false") {
		t.Error(s)
	}
	a.want(200, "PUT", "/bkt/z", nil, []byte("there"))
	try("PreconditionFailed", 412, []string{"If-None-Match: *"}, p1, p3)
	a.want(200, "POST", "/bkt/z?uploadId="+id, []string{"X-Amz-Checksum-Type: FULL_OBJECT", "X-Amz-Checksum-Crc32: " + b64("crc32", []byte("onethree"))}, partsXML(p1, p3))
	a.has("/bkt/z", []byte("onethree"))
	g.nothingBuilding(0)

	// Parts copied from another object.
	data := random(6 * cs)
	a.want(200, "PUT", "/bkt/src", nil, data)
	id = a.start("/bkt/pc")
	var parts []completed
	for n, r := range []string{fmt.Sprintf("bytes=%d-%d", cs, 3*cs-1), "bytes=5-9", ""} {
		h := []string{"X-Amz-Copy-Source: bkt/src"}
		if r != "" {
			h = append(h, "X-Amz-Copy-Source-Range: "+r)
		}
		x := a.want(200, "PUT", fmt.Sprintf("/bkt/pc?partNumber=%d&uploadId=%s", n+1, id), h, nil)
		var out struct{ ETag string }
		xml.Unmarshal(x.body, &out)
		parts = append(parts, completed{n + 1, out.ETag})
	}
	a.fails(400, "InvalidArgument", "PUT", "/bkt/pc?partNumber=9&uploadId="+id, []string{"X-Amz-Copy-Source: bkt/src", fmt.Sprintf("X-Amz-Copy-Source-Range: bytes=0-%d", 6*cs)}, nil)
	a.complete("/bkt/pc", id, parts...)
	a.has("/bkt/pc", slices.Concat(data[cs:3*cs], data[5:10], data))

	// Listing uploads, and aborting them.
	var ids []string
	for n := range 5 {
		ids = append(ids, a.start(fmt.Sprintf("/bkt/up/%d", n/2)))
	}
	a.part("/bkt/up/0", ids[0], 1, []byte("x"))
	g.nothingBuilding(1)
	var got []string
	q := "/bkt?uploads&max-uploads=2&prefix=up/"
	for more := true; more; {
		x := a.want(200, "GET", q, nil, nil)
		var out struct {
			IsTruncated                       bool
			NextKeyMarker, NextUploadIdMarker string
			Upload                            []struct{ Key, UploadId string }
		}
		if err := xml.Unmarshal(x.body, &out); err != nil {
			t.Fatal(err)
		}
		for _, u := range out.Upload {
			got = append(got, u.UploadId)
		}
		more = out.IsTruncated
		q = "/bkt?uploads&max-uploads=2&prefix=up/&key-marker=" + out.NextKeyMarker + "&upload-id-marker=" + out.NextUploadIdMarker
	}
	slices.Sort(got)
	slices.Sort(ids)
	if !slices.Equal(got, ids) {
		t.Errorf("uploads %v, want %v", got, ids)
	}
	for n := range 3 {
		for _, id := range ids {
			a.do("DELETE", fmt.Sprintf("/bkt/up/%d?uploadId=%s", n, id), nil, nil)
		}
	}
	if x := a.want(200, "GET", "/bkt?uploads", nil, nil); bytes.Contains(x.body, []byte("<Upload>")) {
		t.Errorf("%s", x.body)
	}
	g.nothingBuilding(0)
}

// While completing takes long, the answer is kept alive, and an error still told.
func TestSlow(t *testing.T) {
	g, a := setup(t)
	g.s.tick = 10 * time.Millisecond
	id := a.start("/bkt/k")
	p := a.part("/bkt/k", id, 1, []byte("x"))
	var bad atomic.Bool
	g.fail(func(what string) error {
		if what == "command:put-object" {
			time.Sleep(100 * time.Millisecond)
			if bad.Load() {
				return &meta.Error{Code: meta.Internal}
			}
		}
		return nil
	})
	bad.Store(true)
	x := a.complete("/bkt/k", id, p)
	if x.code() != "InternalError" || !bytes.Contains(x.body, []byte("  ")) || xml.Unmarshal(x.body, new(errorXML)) != nil {
		t.Errorf("%q", x.body)
	}
	bad.Store(false)
	x = a.complete("/bkt/k", id, p)
	if !bytes.Contains(x.body, []byte("CompleteMultipartUploadResult")) {
		t.Errorf("%q", x.body)
	}
	a.has("/bkt/k", []byte("x"))
}

func TestListing(t *testing.T) {
	_, a := setup(t)
	keys := []string{"a", "a-b", "a/1", "a/2", "a/b/c", "ab", "abc", "b c+d", "dir/", "dir/x", "e/f/g/h", "ä", "z<&>"}
	for n := range 30 {
		keys = append(keys, fmt.Sprintf("many/%02d", n))
	}
	keys = slices.DeleteFunc(keys, func(k string) bool { return k == "a" }) // there is a folder "a"
	for _, k := range keys {
		a.want(200, "PUT", "/bkt/"+k, nil, nil)
	}
	slices.Sort(keys)
	type listing struct {
		Contents       []struct{ Key, ETag, LastModified string }
		CommonPrefixes []struct{ Prefix string }
		IsTruncated    bool
		KeyCount       int

		NextContinuationToken, NextMarker string
	}
	un := func(s string) string { u, _ := url.QueryUnescape(s); return u }
	for _, prefix := range []string{"", "a", "a/", "ab", "abcd", "man", "many/", "many/1", "dir/", "none", "e/", "a/b/", "b c+"} {
		for _, delimiter := range []string{"", "/"} {
			var want []string
			for _, k := range keys {
				rest, ok := strings.CutPrefix(k, prefix)
				if !ok {
					continue
				}
				if n := strings.Index(rest, "/"); delimiter != "" && n >= 0 {
					k = prefix + rest[:n+1]
				}
				if !slices.Contains(want, k) {
					want = append(want, k)
				}
			}
			for _, v2 := range []bool{true, false} {
				for _, most := range []int{1, 2, 7, 1000} {
					q := url.Values{"prefix": {prefix}, "delimiter": {delimiter}, "max-keys": {strconv.Itoa(most)}, "encoding-type": {"url"}}
					if v2 {
						q.Set("list-type", "2")
					}
					var got []string
					for page := 0; ; page++ {
						var l listing
						x := a.want(200, "GET", "/bkt?"+q.Encode(), nil, nil)
						if err := xml.Unmarshal(x.body, &l); err != nil {
							t.Fatal(err)
						}
						if n := len(l.Contents) + len(l.CommonPrefixes); n > most || v2 && n != l.KeyCount || page > 100 {
							t.Fatalf("%d of at most %d: %s", n, most, x.body)
						}
						var both []string
						for _, c := range l.Contents {
							both = append(both, un(c.Key))
						}
						for _, c := range l.CommonPrefixes {
							both = append(both, un(c.Prefix))
						}
						slices.Sort(both)
						got = append(got, both...)
						if !l.IsTruncated {
							break
						}
						q.Set("continuation-token", l.NextContinuationToken)
						if !v2 {
							q.Del("continuation-token")
							q.Set("marker", un(l.NextMarker))
						}
					}
					if !slices.Equal(got, want) {
						t.Errorf("prefix %q delimiter %q v2 %v max %d:\n got %q\nwant %q", prefix, delimiter, v2, most, got, want)
					}
				}
			}
		}
	}
	for _, after := range []string{"a", "a/1", "a/b", "ab", "dir/", "many/28", "zz", "\xff"} {
		var l listing
		x := a.want(200, "GET", "/bkt?"+url.Values{"list-type": {"2"}, "start-after": {after}}.Encode(), nil, nil)
		if err := xml.Unmarshal(x.body, &l); err != nil {
			t.Fatal(err)
		}
		var got, want []string
		for _, c := range l.Contents {
			got = append(got, c.Key)
		}
		for _, k := range keys {
			if k > after {
				want = append(want, k)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("after %q: %q, want %q", after, got, want)
		}
	}
	a.want(200, "GET", "/bkt?max-keys=0", nil, nil)
	a.fails(400, "InvalidArgument", "GET", "/bkt?max-keys=x", nil, nil)
	a.fails(400, "InvalidArgument", "GET", "/bkt?list-type=2&continuation-token=!", nil, nil)
}

// With a third of all requests to the masters lost, and as many answers, every operation still
// succeeds, and does what it says once.
func TestLostAnswers(t *testing.T) {
	g, a := setup(t)
	var on atomic.Bool
	g.fail(func(what string) error {
		// A third of all requests and a third of the answers to changes. The
		// other steps would only make it more.
		if strings.HasPrefix(what, "put:") || strings.HasPrefix(what, "apply:") || strings.HasPrefix(what, "after:query:") {
			return nil
		}
		if on.Load() && rand.IntN(3) == 0 {
			return errors.New("lost")
		}
		return nil
	})
	on.Store(true)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for n := range 4 {
				k := fmt.Sprintf("/bkt/w%d/%d", w, n)
				data := random(rand.IntN(4 * cs))
				a2 := *a
				if x := a2.do("PUT", k, []string{"If-None-Match: *"}, data); x.status != 200 {
					t.Errorf("put: %d %s %v", x.status, x.body, x.err)
				}
				if x := a2.do("PUT", k+"c", []string{"If-None-Match: *", "X-Amz-Copy-Source: " + k}, nil); x.status != 200 {
					t.Errorf("copy: %d %s %v", x.status, x.body, x.err)
				}
				for _, k := range []string{k, k + "c"} {
					if x := a2.do("GET", k, nil, nil); x.status != 200 || !bytes.Equal(x.body, data) {
						t.Errorf("get: %d %v", x.status, x.err)
					}
				}
				if x := a2.do("DELETE", k, []string{"If-Match: " + quote(md5hex(data))}, nil); x.status != 204 {
					t.Errorf("delete: %d %s %v", x.status, x.body, x.err)
				}
			}
		})
	}
	wg.Wait()
	on.Store(false)
	g.nothingBuilding(0)
	g.fail(nil)
}

// When the cluster can't be reached clients are told to come back.
func TestUnavailable(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/bkt/k", nil, random(3*cs))
	g.http.Config.Handler = nil // only this one is used from here on
	c := client.New(client.Config{Cluster: g.cluster, Gateway: "s3-2", Kind: "s3", Patience: 300 * time.Millisecond})
	defer c.Close()
	s := New(c, Options{})
	do := func(method, target string, body []byte) answer {
		r := g.request(method, target, nil, body)
		a.sign(r, hexsum(body), time.Now())
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return answer{w.Code, w.Header(), w.Body.Bytes(), nil}
	}
	if x := do("GET", "/bkt/k", nil); x.status != 200 {
		t.Fatalf("%s", x.body)
	}
	var fail atomic.Value
	fail.Store("")
	g.fail(func(what string) error {
		if f := fail.Load().(string); f != "" && strings.HasPrefix(what, f) {
			return errors.New("down")
		}
		return nil
	})
	for _, x := range []struct {
		fail, method, target string
		status               int
	}{
		{"query:", "GET", "/bkt", 503}, {"command:", "PUT", "/bkt/n", 500}, {"after:command:put-object", "PUT", "/bkt/n2", 500},
		{"put:", "PUT", "/bkt/n3", 503}, {"query:path", "HEAD", "/bkt/k", 503},
	} {
		fail.Store(x.fail)
		var body []byte
		if x.method == "PUT" {
			body = random(100)
		}
		if y := do(x.method, x.target, body); y.status != x.status || bytes.Contains(y.body, []byte("down")) {
			t.Errorf("%v: %d %s", x, y.status, y.body)
		}
	}
	fail.Store("")
}

// A file that changes while it is read breaks the connection, and one that is
// replaced or removed is read to its end.
func TestChangedWhileRead(t *testing.T) {
	const size = 400 * cs // more than fits in the buffers on the way
	for _, x := range []struct {
		name string
		ok   bool
		fn   func(g *rig, a *user, i *meta.Inode) error
	}{
		{"written", false, func(g *rig, a *user, i *meta.Inode) error {
			_, err := g.c.WriteAt(g.t.Context(), i.Ino, []client.Span{{Off: size - 10, Data: []byte("x")}}, 0)
			return err
		}},
		{"written, then removed", false, func(g *rig, a *user, i *meta.Inode) error {
			if _, err := g.c.WriteAt(g.t.Context(), i.Ino, []client.Span{{Off: size - 10, Data: []byte("x")}}, 0); err != nil {
				return err
			}
			return g.c.RemoveObject(g.t.Context(), &meta.RemoveObject{Bucket: "bkt", Path: "k"})
		}},
		{"truncated", false, func(g *rig, a *user, i *meta.Inode) error {
			_, err := g.c.Truncate(g.t.Context(), i.Ino, 100, 0)
			return err
		}},
		{"replaced", true, func(g *rig, a *user, i *meta.Inode) error {
			a.want(200, "PUT", "/bkt/k", nil, []byte("new"))
			return nil
		}},
		{"removed", true, func(g *rig, a *user, i *meta.Inode) error { a.want(204, "DELETE", "/bkt/k", nil, nil); return nil }},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			g, a := setup(t)
			data := random(size)
			a.want(200, "PUT", "/bkt/k", nil, data)
			i, err := g.c.Path(t.Context(), "bkt", "k")
			if err != nil {
				t.Fatal(err)
			}
			r := g.request("GET", "/bkt/k", nil, nil)
			a.sign(r, hexsum(nil), time.Now())
			resp, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got := make([]byte, 1000)
			io.ReadFull(resp.Body, got)
			if err := x.fn(g, a, i); err != nil {
				t.Fatal(err)
			}
			rest, err := io.ReadAll(resp.Body)
			got = append(got, rest...)
			if x.ok && (err != nil || !bytes.Equal(got, data)) {
				t.Errorf("%d bytes, %v", len(got), err)
			}
			if !x.ok && err == nil {
				t.Errorf("ended well after %d bytes", len(got))
			}
		})
	}
}

// What is made belongs to whoever has the folder it is put in.
func TestOwnerOfFolder(t *testing.T) {
	g, a := setup(t)
	uid, gid := uint32(33), uint32(34)
	a.want(200, "PUT", "/bkt/site/", nil, nil)
	i, err := g.c.Path(t.Context(), "bkt", "site/")
	if err == nil {
		_, err = g.c.SetAttr(t.Context(), &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{UID: &uid, GID: &gid}})
	}
	if err != nil {
		t.Fatal(err)
	}
	a.want(200, "PUT", "/bkt/site/new/file", nil, []byte("x"))
	a.want(200, "PUT", "/bkt/top", nil, []byte("x"))
	for p, want := range map[string]uint32{"site/new/file": uid, "top": 0} {
		if i, err := g.c.Path(t.Context(), "bkt", p); err != nil || i.UID != want {
			t.Errorf("%s: %+v %v", p, i, err)
		}
	}
	if i, err := g.c.Lookup(t.Context(), i.Ino, "new"); err != nil || i.UID != uid || i.GID != gid {
		t.Errorf("%+v %v", i, err)
	}
}

func TestQuota(t *testing.T) {
	g, a := setup(t)
	most := uint64(10_000)
	if _, err := g.c.UpdateBucket(t.Context(), &meta.UpdateBucket{Name: "bkt", Quota: &most}); err != nil {
		t.Fatal(err)
	}
	a.want(200, "PUT", "/bkt/a", nil, random(6000))
	a.want(200, "PUT", "/bkt/a", nil, random(10_000)) // instead of that
	a.fails(403, "QuotaExceeded", "PUT", "/bkt/b", nil, []byte("x"))
	a.fails(403, "QuotaExceeded", "PUT", "/bkt/b", []string{"X-Amz-Copy-Source: /bkt/a"}, nil)
	a.want(200, "PUT", "/bkt/empty", nil, nil)
	a.want(204, "DELETE", "/bkt/a", nil, nil)
	a.want(200, "PUT", "/bkt/b", nil, random(10_000))
}

// TestOwners checks that S3 holds a user with a uid to owner, group and mode.
func TestOwners(t *testing.T) {
	g, root := setup(t)
	ctx := t.Context()
	yes, no := true, false
	posix := func(on *bool) {
		if _, err := g.c.UpdateBucket(ctx, &meta.UpdateBucket{Name: "bkt", Posix: on}); err != nil {
			t.Fatal(err)
		}
	}
	posix(&yes)
	make := func(name string, uid uint32, gids ...uint32) *user {
		return g.user(meta.User{Name: name, UID: uid, GIDs: gids, Grants: []meta.Grant{{Bucket: "bkt", Write: true}}})
	}
	set := func(path string, uid, gid, mode uint32) {
		t.Helper()
		i, err := g.c.Path(ctx, "bkt", path)
		if err == nil {
			_, err = g.c.SetAttr(ctx, &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{UID: &uid, GID: &gid, Mode: &mode}})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	is := func(path string, uid, gid, mode uint32) {
		t.Helper()
		if i, err := g.c.Path(ctx, "bkt", path); err != nil || i.UID != uid || i.GID != gid || i.Mode != mode {
			t.Errorf("%s: %+v %v, want %d:%d %o", path, i, err, uid, gid, mode)
		}
	}
	anna, ben, free := make("anna", 1000, 1000, 50), make("ben", 1001, 1001), make("free", 0, 0)

	for _, d := range []string{"home/", "team/", "tmp/", "read/"} {
		root.want(200, "PUT", "/bkt/"+d, nil, nil)
	}
	root.want(200, "PUT", "/bkt/read/file", nil, []byte("x"))
	root.want(200, "PUT", "/bkt/read/shut", nil, []byte("x"))
	set("home/", 1000, 1000, 0700)
	set("team/", 0, 50, 02770)
	set("tmp/", 0, 0, 01777)
	set("read/", 0, 0, 0755)
	set("read/file", 0, 0, 0644)
	set("read/shut", 0, 0, 0600)

	// Her own folder, new files and folders in it.
	anna.want(200, "PUT", "/bkt/home/a/b", nil, []byte("hers"))
	is("home/a/b", 1000, 1000, 0644)
	anna.want(200, "GET", "/bkt/home/a/b", nil, nil)
	free.fails(403, "AccessDenied", "GET", "/bkt/read/file", nil, nil) // without a uid
	free.fails(403, "AccessDenied", "GET", "/bkt", nil, nil)
	free.fails(403, "AccessDenied", "PUT", "/bkt/tmp/free", nil, []byte("x"))
	free.fails(403, "AccessDenied", "DELETE", "/bkt/read/file", nil, nil)
	free.fails(403, "AccessDenied", "POST", "/bkt/tmp/free?uploads", nil, nil)
	ben.fails(403, "AccessDenied", "GET", "/bkt/home/a/b", nil, nil)
	ben.fails(403, "AccessDenied", "GET", "/bkt/home/none", nil, nil)
	ben.fails(403, "AccessDenied", "PUT", "/bkt/home/a/b", nil, []byte("x"))
	ben.fails(403, "AccessDenied", "PUT", "/bkt/home/c", nil, []byte("x"))
	ben.fails(403, "AccessDenied", "DELETE", "/bkt/home/a/b", nil, nil)
	ben.fails(403, "AccessDenied", "PUT", "/bkt/tmp/x", []string{"X-Amz-Copy-Source: /bkt/home/a/b"}, nil)
	ben.fails(403, "AccessDenied", "POST", "/bkt/home/c?uploads", nil, nil)
	ben.fails(403, "AccessDenied", "GET", "/bkt?prefix=home/", nil, nil)

	// By a group that isn't the first; the folder gives its group on.
	anna.want(200, "PUT", "/bkt/team/new/f", nil, []byte("x"))
	is("team/new/f", 1000, 50, 0644)
	if i, err := g.c.Path(ctx, "bkt", "team/new/f"); err == nil {
		if d, err := g.c.Inode(ctx, i.Parent); err != nil || d.GID != 50 || d.Mode&02000 == 0 {
			t.Errorf("%+v %v", d, err)
		}
	}
	ben.fails(403, "AccessDenied", "GET", "/bkt/team/new/f", nil, nil)

	// To read and not to write.
	anna.want(200, "GET", "/bkt/read/file", nil, nil)
	anna.fails(403, "AccessDenied", "GET", "/bkt/read/shut", nil, nil)
	anna.fails(403, "AccessDenied", "PUT", "/bkt/read/file", nil, []byte("x"))
	anna.fails(403, "AccessDenied", "PUT", "/bkt/read/file", []string{"X-Amz-Copy-Source: /bkt/read/file", "X-Amz-Metadata-Directive: REPLACE"}, nil)
	anna.fails(403, "AccessDenied", "PUT", "/bkt/read/new", nil, []byte("x"))
	anna.fails(403, "AccessDenied", "DELETE", "/bkt/read/file", nil, nil)

	// In a sticky folder everybody's own is their own, and nobody gives files away.
	anna.want(200, "PUT", "/bkt/tmp/a", []string{"X-Amz-Meta-Uid: 0", "X-Amz-Meta-Gid: 50", "X-Amz-Meta-Mode: 0600"}, []byte("x"))
	is("tmp/a", 1000, 50, 0600)
	ben.fails(403, "AccessDenied", "DELETE", "/bkt/tmp/a", nil, nil)
	ben.fails(403, "AccessDenied", "PUT", "/bkt/tmp/a", nil, []byte("x"))
	anna.want(200, "PUT", "/bkt/tmp/copy", []string{"X-Amz-Copy-Source: /bkt/read/file"}, nil)
	is("tmp/copy", 1000, 1000, 0644)
	anna.want(204, "DELETE", "/bkt/tmp/a", nil, nil)

	// Listings leave out what is in folders that are closed.
	list := func(a *user) string {
		b := a.want(200, "GET", "/bkt?list-type=2", nil, nil).body
		var l []string
		for _, m := range regexp.MustCompile("<Key>([^<]*)</Key>").FindAllStringSubmatch(string(b), -1) {
			l = append(l, m[1])
		}
		return strings.Join(l, " ")
	}
	if l, want := list(ben), "home/ read/ read/file read/shut team/ tmp/ tmp/copy"; l != want {
		t.Errorf("ben sees %s\nwant %s", l, want)
	}
	if l, want := list(anna), "home/ home/a/b read/ read/file read/shut team/ team/new/f tmp/ tmp/copy"; l != want {
		t.Errorf("anna sees %s\nwant %s", l, want)
	}

	// An upload in parts is its user's.
	b := anna.want(200, "POST", "/bkt/tmp/parts?uploads", nil, nil).body
	id := regexp.MustCompile("<UploadId>([^<]*)<").FindStringSubmatch(string(b))[1]
	ben.fails(404, "NoSuchUpload", "PUT", "/bkt/tmp/parts?partNumber=1&uploadId="+id, nil, []byte("x"))
	ben.fails(404, "NoSuchUpload", "DELETE", "/bkt/tmp/parts?uploadId="+id, nil, nil)
	anna.want(204, "DELETE", "/bkt/tmp/parts?uploadId="+id, nil, nil)

	// Without it the right to the bucket is all that counts.
	posix(&no)
	ben.want(200, "GET", "/bkt/home/a/b", nil, nil)
	ben.want(200, "GET", "/bkt/read/shut", nil, nil)
	ben.want(200, "PUT", "/bkt/home/bens", nil, []byte("x"))
	is("home/bens", 1000, 1000, 0644) // of the folder's owner
	if l := list(free); l != list(ben) || !strings.Contains(l, "home/a/b") {
		t.Errorf("free sees %s", l)
	}
}

// Without room a program is told so by a code of its own, and nothing is left
// half done.
func TestFull(t *testing.T) {
	g, a := setup(t)
	a.want(200, "PUT", "/bkt/a", nil, []byte("before"))
	g.cluster.Room = func() (bool, error) { return true, &meta.Error{Code: meta.Full} }
	g.fail(func(what string) error {
		if strings.HasPrefix(what, "put:") {
			return &meta.Error{Code: meta.Full}
		}
		return nil
	})
	a.fails(507, "InsufficientStorage", "PUT", "/bkt/a", nil, random(5000))
	a.fails(507, "InsufficientStorage", "PUT", "/bkt/b", nil, random(5000))
	a.fails(404, "NoSuchKey", "GET", "/bkt/b", nil, nil)
	if b := a.want(200, "GET", "/bkt/a", nil, nil); string(b.body) != "before" {
		t.Errorf("%q", b.body)
	}
	a.want(204, "DELETE", "/bkt/a", nil, nil)
}
