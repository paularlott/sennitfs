// Derived from Knot Pro (internal/filestore/s3), copyright Paul Arlott.

// Package s3 serves the cluster's files over the S3 protocol, path-style, with
// requests signed by AWS signature version 4.
package s3

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

const (
	xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"
	// defaultRegion is what clients are told when none is configured.
	defaultRegion = "us-east-1"
	maxXML        = 8 << 20 // 1000 keys of 1 KB, escaped
)

type Options struct {
	Logger *slog.Logger
	// Region is the one requests have to be signed for. With none, any will do
	// and clients are told us-east-1.
	Region string
}

type server struct {
	c        *client.Client
	o        Options
	log      *slog.Logger
	keys     keyCache
	policies policyCache
	now      func() time.Time
	tick     time.Duration // see slow
}

// New returns the S3 server. It has to be given requests as they came, at "/":
// an http.ServeMux in between would redirect keys with "//" in them.
func New(c *client.Client, o Options) http.Handler {
	s := &server{c: c, o: o, log: o.Logger, keys: keyCache{m: map[keyID]*keyEntry{}}, policies: policyCache{m: map[string]*policyEntry{}}, now: time.Now, tick: 10 * time.Second}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s
}

func (s *server) region() string {
	if s.o.Region == "" {
		return defaultRegion
	}
	return s.o.Region
}

// request is one request, with who made it once that is known.
type request struct {
	s      *server
	w      *idleWriter
	r      *http.Request
	rc     *http.ResponseController
	ctx    context.Context
	q      url.Values
	user   *meta.User
	sig    *sigRequest
	key    []byte // signing key, for signatures within the body
	bucket string
	object string
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	rq := &request{s: s, w: &idleWriter{ResponseWriter: w, rc: rc}, r: r, rc: rc, ctx: r.Context()}
	id := make([]byte, 8)
	rand.Read(id)
	w.Header().Set("X-Amz-Request-Id", strings.ToUpper(hex.EncodeToString(id)))
	w.Header().Set("Server", "SennitFS")
	start := time.Now()
	defer func() {
		// The connection may be used again.
		rc.SetWriteDeadline(time.Time{})
		user := ""
		if rq.user != nil {
			user = rq.user.Name
		}
		// Not the query: that of a presigned URL is as good as a password.
		s.log.Debug("S3 request", "method", r.Method, "path", r.URL.Path, "status", rq.w.status, "user", user, "took", time.Since(start))
	}()
	if err := rq.serve(); err != nil {
		rq.fail(err)
	}
}

func (rq *request) serve() (err error) {
	if rq.q, err = url.ParseQuery(rq.r.URL.RawQuery); err != nil {
		return &s3Error{http.StatusBadRequest, "InvalidURI", "Couldn't parse the specified URI"}
	}
	sig, k, err := rq.s.authenticate(rq.r, rq.q)
	if err != nil {
		return err
	}
	if rq.sig, rq.user = sig, new(meta.User); k != nil {
		rq.key, rq.user = k.key, &k.user
	}
	if sig.Presigned {
		// SDKs put headers in the query of a presigned URL. All of it is signed.
		h := rq.r.Header.Clone()
		for k, v := range rq.q {
			if l := strings.ToLower(k); strings.HasPrefix(l, "x-amz-") && !authParams[l] && h.Get(k) == "" {
				h[http.CanonicalHeaderKey(k)] = v
				delete(rq.q, k)
			}
		}
		rq.r = rq.r.WithContext(rq.ctx) // a copy
		rq.r.Header = h
	}
	for k := range rq.r.Header {
		l, v := strings.ToLower(k), rq.r.Header.Get(k)
		if what := refused(l, v); what != "" {
			return notImplemented(what)
		}
		if asksACL(l, v) {
			return errNoACL
		}
	}
	rq.bucket, rq.object, _ = strings.Cut(strings.TrimPrefix(rq.r.URL.Path, "/"), "/")
	o := rq.route()
	if o == nil {
		return notImplemented(rq.r.Method + " with these parameters")
	}
	for k, v := range rq.r.Header {
		if l := strings.ToLower(k); v[0] != "" && !o.takes(l) {
			return notImplemented(l + " in such a request")
		}
	}
	for k := range rq.q {
		if !authParams[strings.ToLower(k)] && k != "x-id" && !slices.Contains(o.params, k) {
			// Not ignored: PUT with ?something must not replace the object.
			return notImplemented("parameter " + k)
		}
	}
	if err := rq.permit(o); err != nil {
		return err
	}
	return rq.hide(o, o.run(rq))
}

var authParams = map[string]bool{"x-amz-algorithm": true, "x-amz-credential": true, "x-amz-date": true, "x-amz-expires": true,
	"x-amz-signedheaders": true, "x-amz-signature": true, "x-amz-content-sha256": true}

// refused names what a header asks for that this server would otherwise
// silently not do.
func refused(name, value string) string {
	n, ok := strings.CutPrefix(name, "x-amz-")
	if !ok || value == "" {
		return ""
	}
	for _, p := range []string{"server-side-encryption", "copy-source-server-side-encryption",
		"website-redirect-location", "write-offset-bytes", "expected-bucket-owner", "source-expected-bucket-owner",
		"security-token", "rename-source", "if-match-"} {
		if strings.HasPrefix(n, p) {
			return name
		}
	}
	return ""
}

// takes says whether an operation does what a header asks for, of those that only
// some do. Passed over they would leave out what somebody relies on.
func (o *operation) takes(name string) bool {
	switch {
	case name == "x-amz-tagging" || strings.HasPrefix(name, "x-amz-object-lock-"):
		return o == opPut || o == opCopy || o == opStartUpload
	case name == "x-amz-tagging-directive":
		return o == opCopy
	case name == "x-amz-bucket-object-lock-enabled":
		return o == opCreateBucket
	case name == "x-amz-bypass-governance-retention":
		return o == opDelete || o == opDeleteObjects || o == opSetRetention
	}
	return true
}

type access int

const (
	anyone access = iota // with a valid signature, or as the operation has it
	read
	write
	admin
)

// operation is one of S3's, with the query parameters it knows, and its name in a
// policy.
type operation struct {
	run    func(*request) error
	access access
	params []string
	action string
}

var (
	opListBuckets     = &operation{(*request).listBuckets, anyone, []string{"max-buckets", "prefix", "continuation-token", "bucket-region"}, ""}
	opCreateBucket    = &operation{(*request).createBucket, anyone, nil, ""} // but see there
	opDeleteBucket    = &operation{(*request).deleteBucket, admin, nil, "DeleteBucket"}
	opHeadBucket      = &operation{(*request).headBucket, read, nil, "ListBucket"}
	opLocation        = &operation{(*request).location, read, []string{"location"}, "GetBucketLocation"}
	opVersioning      = &operation{(*request).versioning, read, []string{"versioning"}, "GetBucketVersioning"}
	opSetVersioning   = &operation{(*request).setVersioning, admin, []string{"versioning"}, "PutBucketVersioning"}
	opVersions        = &operation{(*request).listVersions, read, []string{"versions", "prefix", "delimiter", "key-marker", "version-id-marker", "max-keys", "encoding-type"}, "ListBucketVersions"}
	opLifecycle       = &operation{(*request).lifecycle, read, []string{"lifecycle"}, "GetLifecycleConfiguration"}
	opSetLifecycle    = &operation{(*request).setLifecycle, admin, []string{"lifecycle"}, "PutLifecycleConfiguration"}
	opDeleteLifecycle = &operation{(*request).deleteLifecycle, admin, []string{"lifecycle"}, "PutLifecycleConfiguration"}
	opBucketLock      = &operation{(*request).bucketLock, read, []string{"object-lock"}, "GetBucketObjectLockConfiguration"}
	opPolicy          = &operation{(*request).policy, admin, []string{"policy"}, "GetBucketPolicy"}
	opSetPolicy       = &operation{(*request).setPolicy, admin, []string{"policy"}, "PutBucketPolicy"}
	opDeletePolicy    = &operation{(*request).deletePolicy, admin, []string{"policy"}, "DeleteBucketPolicy"}
	opBucketACL       = &operation{(*request).bucketACL, read, []string{"acl"}, "GetBucketAcl"}
	opSetBucketACL    = &operation{noACL, admin, []string{"acl"}, "PutBucketAcl"}
	opObjectACL       = &operation{(*request).objectACL, read, []string{"acl", "versionId"}, "GetObjectAcl"}
	opSetObjectACL    = &operation{noACL, write, []string{"acl", "versionId"}, "PutObjectAcl"}
	opSetBucketLock   = &operation{(*request).setBucketLock, admin, []string{"object-lock"}, "PutBucketObjectLockConfiguration"}
	opList            = &operation{(*request).list, read, []string{"list-type", "prefix", "delimiter", "marker", "max-keys",
		"encoding-type", "continuation-token", "start-after", "fetch-owner"}, "ListBucket"}
	opDeleteObjects = &operation{(*request).deleteObjects, anyone, []string{"delete"}, ""}
	opGet           = &operation{(*request).get, read, []string{"response-content-type", "response-content-disposition",
		"response-cache-control", "response-content-encoding", "response-content-language", "response-expires", "versionId", "partNumber"}, "GetObject"}
	opPut            = &operation{(*request).put, write, nil, "PutObject"}
	opCopy           = &operation{(*request).copy, write, nil, "PutObject"}
	opDelete         = &operation{(*request).delete, write, []string{"versionId"}, "DeleteObject"}
	opAttributes     = &operation{(*request).attributes, read, []string{"attributes", "versionId"}, "GetObject"}
	opAbsent         = &operation{(*request).absent, read, slices.Collect(maps.Keys(absent)), "ListBucket"}
	opTagging        = &operation{(*request).tagging, read, []string{"tagging", "versionId"}, "GetObjectTagging"}
	opSetTagging     = &operation{(*request).setTagging, write, []string{"tagging", "versionId"}, "PutObjectTagging"}
	opDeleteTagging  = &operation{(*request).deleteTagging, write, []string{"tagging", "versionId"}, "DeleteObjectTagging"}
	opRetention      = &operation{(*request).retention, read, []string{"retention", "versionId"}, "GetObjectRetention"}
	opSetRetention   = &operation{(*request).setRetention, write, []string{"retention", "versionId"}, "PutObjectRetention"}
	opLegalHold      = &operation{(*request).legalHold, read, []string{"legal-hold", "versionId"}, "GetObjectLegalHold"}
	opSetLegalHold   = &operation{(*request).setLegalHold, write, []string{"legal-hold", "versionId"}, "PutObjectLegalHold"}
	opListUploads    = &operation{(*request).listUploads, read, []string{"uploads", "prefix", "key-marker", "upload-id-marker", "max-uploads", "encoding-type"}, "ListBucketMultipartUploads"}
	opStartUpload    = &operation{(*request).startUpload, write, []string{"uploads"}, "PutObject"}
	opPutPart        = &operation{(*request).putPart, write, []string{"uploadId", "partNumber"}, "PutObject"}
	opCopyPart       = &operation{(*request).copyPart, write, []string{"uploadId", "partNumber"}, "PutObject"}
	opListParts      = &operation{(*request).listParts, read, []string{"uploadId", "max-parts", "part-number-marker"}, "ListMultipartUploadParts"}
	opCompleteUpload = &operation{(*request).completeUpload, write, []string{"uploadId"}, "PutObject"}
	opAbortUpload    = &operation{(*request).abortUpload, write, []string{"uploadId"}, "AbortMultipartUpload"}
)

// about has what a parameter names of a bucket or an object: settings, tags and
// the like.
var about = []struct {
	name   string
	object bool
	by     map[string]*operation
}{
	{"policy", false, map[string]*operation{"GET": opPolicy, "PUT": opSetPolicy, "DELETE": opDeletePolicy}},
	{"acl", false, map[string]*operation{"GET": opBucketACL, "PUT": opSetBucketACL}},
	{"acl", true, map[string]*operation{"GET": opObjectACL, "PUT": opSetObjectACL}},
	{"versioning", false, map[string]*operation{"GET": opVersioning, "PUT": opSetVersioning}},
	{"versions", false, map[string]*operation{"GET": opVersions}},
	{"lifecycle", false, map[string]*operation{"GET": opLifecycle, "PUT": opSetLifecycle, "DELETE": opDeleteLifecycle}},
	{"object-lock", false, map[string]*operation{"GET": opBucketLock, "PUT": opSetBucketLock}},
	{"attributes", true, map[string]*operation{"GET": opAttributes}},
	{"cors", false, map[string]*operation{"GET": opAbsent}},
	{"encryption", false, map[string]*operation{"GET": opAbsent}},
	{"publicAccessBlock", false, map[string]*operation{"GET": opAbsent}},
	{"replication", false, map[string]*operation{"GET": opAbsent}},
	{"tagging", false, map[string]*operation{"GET": opAbsent}},
	{"website", false, map[string]*operation{"GET": opAbsent}},
	{"tagging", true, map[string]*operation{"GET": opTagging, "PUT": opSetTagging, "DELETE": opDeleteTagging}},
	{"retention", true, map[string]*operation{"GET": opRetention, "PUT": opSetRetention}},
	{"legal-hold", true, map[string]*operation{"GET": opLegalHold, "PUT": opSetLegalHold}},
}

// route finds the operation, nil for one that isn't supported. Parameters it
// doesn't look at are refused by the caller if the operation doesn't know them.
func (rq *request) route() *operation {
	method, copying := rq.r.Method, rq.r.Header.Get("X-Amz-Copy-Source") != ""
	for _, x := range about {
		if rq.bucket != "" && rq.q.Has(x.name) && x.object == (rq.object != "") {
			return x.by[method] // nil for one that there isn't
		}
	}
	switch {
	case rq.bucket == "":
		if method == http.MethodGet {
			return opListBuckets
		}
	case rq.object == "":
		switch method {
		case http.MethodGet:
			switch {
			case rq.q.Has("location"):
				return opLocation
			case rq.q.Has("uploads"):
				return opListUploads
			}
			return opList
		case http.MethodHead:
			return opHeadBucket
		case http.MethodPut:
			return opCreateBucket
		case http.MethodDelete:
			return opDeleteBucket
		case http.MethodPost:
			if rq.q.Has("delete") {
				return opDeleteObjects
			}
		}
	case rq.q.Has("uploadId"):
		switch method {
		case http.MethodGet:
			return opListParts
		case http.MethodPut:
			if copying {
				return opCopyPart
			}
			return opPutPart
		case http.MethodPost:
			return opCompleteUpload
		case http.MethodDelete:
			return opAbortUpload
		}
	default:
		switch method {
		case http.MethodGet, http.MethodHead:
			return opGet
		case http.MethodPut:
			if copying {
				return opCopy
			}
			return opPut
		case http.MethodDelete:
			return opDelete
		case http.MethodPost:
			if rq.q.Has("uploads") {
				return opStartUpload
			}
		}
	}
	return nil
}

// readXML reads a small body whole, and so checks it, before it is looked at.
func (rq *request) readXML(v any, withChecksums, optional bool) error {
	b, err := rq.body(withChecksums)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(b, maxXML+1))
	if err != nil {
		return err
	}
	if len(data) == 0 && optional {
		return nil
	}
	if len(data) > maxXML || xml.Unmarshal(data, v) != nil {
		return errMalformedXML
	}
	return nil
}

// answered is what slow is to answer, with headers.
type answered struct {
	body    any
	headers map[string]string
}

// slow answers with what fn returns. If that takes long, the answer is begun
// and kept alive with spaces, as S3 does, or clients would give up and ask
// again. An error then comes in an answer of status 200, which SDKs look for.
func (rq *request) slow(fn func() (any, error)) error {
	begun := false
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(rq.s.tick)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			if begun {
				io.WriteString(rq.w, " ")
			} else {
				begun = true
				rq.w.Header().Set("Content-Type", "application/xml")
				io.WriteString(rq.w, xml.Header)
			}
			rq.rc.Flush()
		}
	}()
	v, err := func() (any, error) {
		defer func() { close(stop); <-stopped }()
		return fn()
	}()
	if a, ok := v.(answered); ok {
		for k, x := range a.headers { // once it is begun they can't be sent
			if x != "" && !begun {
				rq.w.Header().Set(k, x)
			}
		}
		v = a.body
	}
	if !begun {
		if err != nil {
			return err
		}
		return rq.xml(http.StatusOK, v)
	}
	if err != nil {
		se := mapError(err)
		rq.logError(se, err)
		v = rq.errorXML(se)
	}
	xml.NewEncoder(rq.w).Encode(v)
	return nil
}

func s3Time(ns int64) string { return time.Unix(0, ns).UTC().Format("2006-01-02T15:04:05.000Z") }

func quote(etag string) string { return `"` + etag + `"` }

// ---- buckets

type owner struct {
	ID          string
	DisplayName string
}

func (rq *request) owner() *owner {
	if rq.user.Key == "" {
		return &owner{"anonymous", "anonymous"}
	}
	return &owner{rq.user.Name, rq.user.Name}
}

func (rq *request) listBuckets() error {
	if rq.user.Key == "" {
		return errAccessDenied
	}
	q := rq.q
	most, err := number(q, "max-buckets", 10000)
	if err != nil || q.Has("max-buckets") && most == 0 {
		return invalid("max-buckets must be from 1 to 10000")
	}
	after, err := base64.RawURLEncoding.DecodeString(q.Get("continuation-token"))
	if err != nil {
		return invalid("The continuation token provided is incorrect")
	}
	l, err := rq.s.c.Buckets(rq.ctx)
	if err != nil {
		return err
	}
	if r := q.Get("bucket-region"); r != "" && r != rq.s.region() {
		l = nil // all are in the one there is
	}
	slices.SortFunc(l, func(a, b *meta.Bucket) int { return strings.Compare(a.Name, b.Name) })
	type bucket struct{ Name, CreationDate string }
	out := struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		Xmlns   string   `xml:"xmlns,attr"`
		Owner   *owner
		Buckets []bucket `xml:"Buckets>Bucket"`

		ContinuationToken string `xml:",omitempty"`
		Prefix            string `xml:",omitempty"`
	}{Xmlns: xmlns, Owner: rq.owner(), Prefix: q.Get("prefix")}
	for _, b := range l {
		if b.Name <= string(after) || !strings.HasPrefix(b.Name, q.Get("prefix")) || !rq.user.May(b.Name, false) {
			continue
		}
		if len(out.Buckets) == most {
			out.ContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(out.Buckets[most-1].Name))
			break
		}
		out.Buckets = append(out.Buckets, bucket{b.Name, s3Time(b.Created)})
	}
	return rq.xml(http.StatusOK, out)
}

func (rq *request) headBucket() error {
	if _, err := rq.s.c.Bucket(rq.ctx, rq.bucket); err != nil {
		return err
	}
	rq.w.Header().Set("X-Amz-Bucket-Region", rq.s.region())
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

func (rq *request) location() error {
	if _, err := rq.s.c.Bucket(rq.ctx, rq.bucket); err != nil {
		return err
	}
	region := rq.s.region()
	if region == defaultRegion {
		region = "" // as S3 has it
	}
	return rq.xml(http.StatusOK, struct {
		XMLName xml.Name `xml:"LocationConstraint"`
		Xmlns   string   `xml:"xmlns,attr"`
		Region  string   `xml:",chardata"`
	}{Xmlns: xmlns, Region: region})
}

func (rq *request) createBucket() error {
	var in struct {
		XMLName xml.Name `xml:"CreateBucketConfiguration"`
	}
	if err := rq.readXML(&in, true, true); err != nil {
		return err
	}
	errOwned := &s3Error{http.StatusConflict, "BucketAlreadyOwnedByYou", "The bucket exists already"}
	if !rq.user.Admin {
		// Some clients, rclone for one, make sure of the bucket this way before
		// they write, and are content when it is there.
		if rq.user.May(rq.bucket, false) {
			if _, err := rq.s.c.Bucket(rq.ctx, rq.bucket); err == nil {
				return errOwned
			}
		}
		return errAccessDenied
	}
	copies := 0 // as many as fit the cluster
	var groups []meta.Group
	if v := rq.r.Header.Get("X-SennitFS-Copies"); v != "" {
		var err error
		if copies, groups, err = meta.ParseCopies(v); err != nil {
			return invalid("x-sennitfs-copies: " + err.Error())
		}
	}
	writes := meta.DefaultWriteCopies
	if v := rq.r.Header.Get("X-SennitFS-Write-Copies"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 9 || copies > 0 && n > copies {
			return invalid("x-sennitfs-write-copies must be from 1 to the number of copies")
		}
		writes = n
	}
	chunk := uint64(0)
	if v := rq.r.Header.Get("X-SennitFS-Chunk-Size"); v != "" {
		var err error
		if chunk, err = strconv.ParseUint(v, 10, 32); err != nil || !meta.ValidChunkSize(chunk) {
			return invalid("x-sennitfs-chunk-size must be a power of 2 from 4096 to 4194304")
		}
	}
	lock := false
	switch v := rq.r.Header.Get("X-Amz-Bucket-Object-Lock-Enabled"); {
	case strings.EqualFold(v, "true"):
		lock = true
	case v != "" && !strings.EqualFold(v, "false"):
		return invalid("x-amz-bucket-object-lock-enabled must be true or false")
	}
	_, err := rq.s.c.CreateBucket(rq.ctx, &meta.CreateBucket{Name: rq.bucket, Copies: copies, Groups: groups, WriteCopies: writes, ChunkSize: uint32(chunk), Lock: lock})
	switch meta.CodeOf(err) {
	case meta.OK:
	case meta.Exists:
		return errOwned
	case meta.Invalid:
		if meta.ValidBucket(rq.bucket) { // so it is about the rest, as a tag that no disk has
			return invalid(err.Error())
		}
		return &s3Error{http.StatusBadRequest, "InvalidBucketName", "The specified bucket is not valid: 3 to 63 lower-case letters, digits, dots and dashes"}
	default:
		return err
	}
	rq.w.Header().Set("Location", "/"+rq.bucket)
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

func (rq *request) deleteBucket() error {
	if err := rq.s.c.DeleteBucket(rq.ctx, rq.bucket); err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}
