// Derived from Knot Pro (internal/filestore/s3), copyright Paul Arlott.

package s3

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

const (
	algorithm        = "AWS4-HMAC-SHA256"
	amzDateFormat    = "20060102T150405Z"
	unsignedPayload  = "UNSIGNED-PAYLOAD"
	streamingSigned  = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	streamingSignedT = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	streamingUnsignT = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	maxClockSkew     = 15 * time.Minute
	maxPresignExpiry = 7 * 24 * time.Hour
	emptySHA256      = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// sigRequest is a parsed SigV4 signature.
type sigRequest struct {
	AccessKey     string
	Date          string // yyyymmdd from the credential scope
	Region        string
	SignedHeaders []string
	Signature     string
	AmzDate       string
	PayloadHash   string
	Presigned     bool
}

func (sr *sigRequest) scope() string { return sr.Date + "/" + sr.Region + "/s3/aws4_request" }

func malformed(text string) error {
	return &s3Error{http.StatusBadRequest, "AuthorizationHeaderMalformed", text}
}

// parseSignature reads the signature from the Authorization header or, for
// presigned URLs, the query. It checks the times but not the signature. Without
// one there is no access key.
func parseSignature(r *http.Request, q url.Values, now time.Time) (*sigRequest, error) {
	sr := &sigRequest{}
	var credential string
	expires := time.Duration(-1)
	switch auth := r.Header.Get("Authorization"); {
	case auth != "":
		fields, ok := strings.CutPrefix(auth, algorithm+" ")
		if !ok {
			return nil, malformed("Only AWS signature version 4 (" + algorithm + ") is supported")
		}
		for _, f := range strings.Split(fields, ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(f), "=")
			switch k {
			case "Credential":
				credential = v
			case "SignedHeaders":
				sr.SignedHeaders = strings.Split(v, ";")
			case "Signature":
				sr.Signature = v
			}
		}
		sr.AmzDate = r.Header.Get("X-Amz-Date")
		if sr.AmzDate == "" && slices.Contains(sr.SignedHeaders, "date") {
			if t, err := mail.ParseDate(r.Header.Get("Date")); err == nil { // boto3 writes the zone as -0000
				sr.AmzDate = t.UTC().Format(amzDateFormat)
			}
		}
		if sr.PayloadHash = r.Header.Get("X-Amz-Content-Sha256"); sr.PayloadHash == "" {
			return nil, &s3Error{http.StatusBadRequest, "InvalidRequest", "Missing required header for this request: x-amz-content-sha256"}
		}
	case q.Has("X-Amz-Algorithm"):
		if q.Get("X-Amz-Algorithm") != algorithm {
			return nil, malformed("Only AWS signature version 4 (" + algorithm + ") is supported")
		}
		sr.Presigned = true
		credential = q.Get("X-Amz-Credential")
		sr.SignedHeaders = strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
		sr.Signature = q.Get("X-Amz-Signature")
		sr.AmzDate = q.Get("X-Amz-Date")
		n, err := strconv.Atoi(q.Get("X-Amz-Expires"))
		if err != nil || n < 1 || n > int(maxPresignExpiry/time.Second) {
			return nil, &s3Error{http.StatusBadRequest, "AuthorizationQueryParametersError", "X-Amz-Expires must be from 1 to 604800 seconds"}
		}
		expires = time.Duration(n) * time.Second
		sr.PayloadHash = unsignedPayload
		if h := q.Get("X-Amz-Content-Sha256"); h != "" {
			sr.PayloadHash = h
		} else if h := r.Header.Get("X-Amz-Content-Sha256"); h != "" {
			sr.PayloadHash = h // it has to be a signed header, see below
		}
	case q.Has("AWSAccessKeyId"):
		return nil, malformed("Only AWS signature version 4 (" + algorithm + ") is supported")
	default:
		// Nobody in particular, whom a policy may let in.
		sr.PayloadHash = cmp.Or(r.Header.Get("X-Amz-Content-Sha256"), unsignedPayload)
		if sr.PayloadHash == streamingSigned || sr.PayloadHash == streamingSignedT {
			return nil, errAccessDenied
		}
		return sr, nil
	}

	// The access key may itself contain "/": the scope is the last four parts.
	p := strings.Split(credential, "/")
	n := len(p) - 4
	if n < 1 || p[n+3] != "aws4_request" || p[n+2] != "s3" {
		return nil, malformed("The credential must be <access key>/<yyyymmdd>/<region>/s3/aws4_request")
	}
	sr.AccessKey, sr.Date, sr.Region = strings.Join(p[:n], "/"), p[n], p[n+1]
	t, err := time.Parse(amzDateFormat, sr.AmzDate)
	if err != nil || sr.AmzDate[:8] != sr.Date {
		return nil, malformed("The date of the request is missing, or isn't that of the credential")
	}
	if sr.AccessKey == "" || len(sr.AccessKey) > 256 || len(sr.Region) > 64 || sr.Signature == "" {
		return nil, malformed("The authorization is incomplete")
	}
	switch d := now.Sub(t); {
	case d < -maxClockSkew, expires < 0 && d > maxClockSkew:
		return nil, &s3Error{http.StatusForbidden, "RequestTimeTooSkewed", "The difference between the request time and the server's time is too large"}
	case expires >= 0 && d > expires:
		return nil, &s3Error{http.StatusForbidden, "AccessDenied", "Request has expired"}
	}

	// What isn't signed could have been added by anybody who holds a presigned
	// URL, such as a copy source.
	if !slices.Contains(sr.SignedHeaders, "host") {
		return nil, malformed("The host header must be signed")
	}
	for k := range r.Header {
		k = strings.ToLower(k)
		if !strings.HasPrefix(k, "x-amz-") && !strings.HasPrefix(k, "x-sennitfs-") || slices.Contains(sr.SignedHeaders, k) {
			continue
		}
		if k == "x-amz-content-sha256" && !sr.Presigned {
			continue // always part of what is signed
		}
		return nil, &s3Error{http.StatusForbidden, "AccessDenied", "There were headers present in the request which were not signed: " + k}
	}
	return sr, nil
}

// uriEncode applies the SigV4 URI encoding: unreserved characters are kept,
// everything else is percent-encoded with upper-case hex.
func uriEncode(s string, encodeSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isUnreserved(c) || c == '/' && !encodeSlash {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}

// isUnreserved reports whether c is a character SigV4 never encodes.
func isUnreserved(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~'
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// canonicalURI is the path of the canonical request: the path as the client
// sent it, so the signature covers the escapes the client made. Escapes keep
// their place, with upper-case hex; a raw character that is neither unreserved
// nor a separator is encoded.
func canonicalURI(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); i++ {
		if p[i] == '%' && i+2 < len(p) && isHexDigit(p[i+1]) && isHexDigit(p[i+2]) {
			b.WriteString(strings.ToUpper(p[i : i+3]))
			i += 2
		} else {
			b.WriteString(uriEncode(p[i:i+1], false))
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values, presigned bool) string {
	var pairs [][2]string
	for k, vs := range q {
		if presigned && k == "X-Amz-Signature" {
			continue
		}
		for _, v := range vs {
			pairs = append(pairs, [2]string{uriEncode(k, true), uriEncode(v, true)})
		}
	}
	slices.SortFunc(pairs, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p[0] + "=" + p[1]
	}
	return strings.Join(out, "&")
}

func headerValue(r *http.Request, name string) string {
	switch name {
	case "host":
		return r.Host
	case "content-length":
		if v := r.Header.Get("Content-Length"); v != "" {
			return v
		}
		if r.ContentLength >= 0 {
			return strconv.FormatInt(r.ContentLength, 10)
		}
		return ""
	case "transfer-encoding":
		return strings.Join(r.TransferEncoding, ",")
	}
	var values []string
	for _, v := range r.Header.Values(name) {
		values = append(values, strings.Join(strings.Fields(v), " "))
	}
	return strings.Join(values, ",")
}

func canonicalRequest(r *http.Request, q url.Values, sr *sigRequest) string {
	var h strings.Builder
	for _, n := range sr.SignedHeaders {
		h.WriteString(n + ":" + headerValue(r, n) + "\n")
	}
	return strings.Join([]string{r.Method, canonicalURI(r.URL), canonicalQuery(q, sr.Presigned),
		h.String(), strings.Join(sr.SignedHeaders, ";"), sr.PayloadHash}, "\n")
}

func sha256Hex(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// signed says whether signature is the one of text, in constant time.
func signed(key []byte, text, signature string) bool {
	want, err := hex.DecodeString(signature)
	return err == nil && hmac.Equal(hmacSHA256(key, text), want)
}

func stringToSign(r *http.Request, q url.Values, sr *sigRequest) string {
	return algorithm + "\n" + sr.AmzDate + "\n" + sr.scope() + "\n" + sha256Hex(canonicalRequest(r, q, sr))
}

// ---- signing keys

const (
	keyLasts     = 30 * time.Second // as the design promises for a removed user
	missingLasts = 3 * time.Second
	maxKeys      = 4096
)

type keyID struct{ access, date, region string }

type keyEntry struct {
	key  []byte // nil when there is no such user
	user meta.User
	at   time.Time // when it was asked for
}

type keyCache struct {
	mu sync.Mutex
	m  map[keyID]*keyEntry
}

func (k *keyCache) get(id keyID, now time.Time) *keyEntry {
	k.mu.Lock()
	defer k.mu.Unlock()
	if e := k.m[id]; e != nil && !e.old(now) {
		return e
	}
	return nil
}

func (e *keyEntry) old(now time.Time) bool {
	lasts := keyLasts
	if e.key == nil {
		lasts = missingLasts
	}
	age := now.Sub(e.at)
	return age < 0 || age >= lasts
}

func (k *keyCache) put(id keyID, e *keyEntry, now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.m) >= maxKeys {
		for i, x := range k.m {
			if x.old(now) {
				delete(k.m, i)
			}
		}
		if len(k.m) >= maxKeys {
			clear(k.m)
		}
	}
	k.m[id] = e
}

func (s *server) askKey(ctx context.Context, id keyID) (*keyEntry, error) {
	e := &keyEntry{at: s.now()}
	k, err := s.c.SigningKey(ctx, &meta.QSigningKey{AccessKey: id.access, Date: id.date, Region: id.region, Service: "s3"})
	switch {
	case err == nil && len(k.Key) > 0:
		e.key, e.user = k.Key, k.User
	case err == nil || meta.CodeOf(err) == meta.NoEntry:
	default:
		return nil, err
	}
	s.keys.put(id, e, s.now())
	return e, nil
}

// authenticate checks the signature of a request, except those of its body.
// authenticate finds out who made a request. There is no key for one that isn't
// signed.
func (s *server) authenticate(r *http.Request, q url.Values) (*sigRequest, *keyEntry, error) {
	sr, err := parseSignature(r, q, s.now().UTC())
	if err != nil {
		return nil, nil, err
	}
	if sr.AccessKey == "" {
		return sr, nil, nil
	}
	if s.o.Region != "" && sr.Region != s.o.Region {
		return nil, nil, malformed("The authorization is for region '" + sr.Region + "', expecting '" + s.o.Region + "'")
	}
	id := keyID{sr.AccessKey, sr.Date, sr.Region}
	e, asked := s.keys.get(id, s.now()), false
	if e == nil {
		if e, err = s.askKey(r.Context(), id); err != nil {
			return nil, nil, err
		}
		asked = true
	}
	sts := stringToSign(r, q, sr)
	ok := e.key != nil && signed(e.key, sts, sr.Signature)
	if !ok && e.key != nil && !asked && s.now().Sub(e.at) > missingLasts {
		// The secret may have been changed since.
		if e, err = s.askKey(r.Context(), id); err != nil {
			return nil, nil, err
		}
		ok = e.key != nil && signed(e.key, sts, sr.Signature)
	}
	if e.key == nil {
		return nil, nil, &s3Error{http.StatusForbidden, "InvalidAccessKeyId", "The access key Id you provided does not exist in our records"}
	}
	if !ok {
		return nil, nil, errSignature
	}
	return sr, e, nil
}
