package s3

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const checksumPrefix = "x-amz-checksum-"

var (
	castagnoli = crc32.MakeTable(crc32.Castagnoli)
	nvme       = crc64.MakeTable(0x9a6c9329ac4bc9b5)
)

func newChecksum(name string) hash.Hash {
	switch strings.TrimPrefix(name, checksumPrefix) {
	case "crc32":
		return crc32.NewIEEE()
	case "crc32c":
		return crc32.New(castagnoli)
	case "crc64nvme":
		return crc64.New(nvme)
	case "sha1":
		return sha1.New()
	case "sha256":
		return sha256.New()
	}
	return nil
}

// check is something the body has to match.
type check struct {
	name string
	h    hash.Hash
	want []byte // nil: it comes in a trailer
	bad  *s3Error
}

func badChecksum(name string) *s3Error {
	return &s3Error{http.StatusBadRequest, "BadDigest", "The " + name + " you specified did not match what we received"}
}

// checksums reads the x-amz-checksum-* headers that have a value.
func checksums(h http.Header) (list []*check, err error) {
	for k := range h {
		k = strings.ToLower(k)
		if !strings.HasPrefix(k, checksumPrefix) || k == "x-amz-checksum-algorithm" || k == "x-amz-checksum-type" || k == "x-amz-checksum-mode" {
			continue
		}
		c := &check{name: k, h: newChecksum(k), bad: badChecksum(k)}
		if c.h == nil {
			return nil, notImplemented(k)
		}
		if c.want, err = base64.StdEncoding.DecodeString(h.Get(k)); err != nil || len(c.want) != c.h.Size() {
			return nil, &s3Error{http.StatusBadRequest, "InvalidRequest", "Value for " + k + " header is invalid"}
		}
		list = append(list, c)
	}
	return list, nil
}

// body is the content of a request. It gives io.EOF only after everything the
// client said about the content turned out to be true.
type body struct {
	src     io.Reader
	chunked *chunkedReader
	size    int64 // -1 when it isn't known
	n       int64
	checks  []*check
	err     error
}

// body returns the content of the request. withChecksums is false where the
// checksum headers are about something else.
func (rq *request) body(withChecksums bool) (*body, error) {
	h := rq.r.Header
	b := &body{size: rq.r.ContentLength}
	raw := &idleReader{rq.r.Body, rq.rc}
	hashed := false
	switch p := rq.sig.PayloadHash; p {
	case unsignedPayload:
		b.src = raw
	case streamingSigned, streamingSignedT, streamingUnsignT:
		key := rq.key
		if p == streamingUnsignT {
			key = nil
		}
		b.chunked = newChunkedReader(raw, key, rq.sig)
		b.src = b.chunked
		n, err := strconv.ParseInt(h.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil || n < 0 {
			return nil, &s3Error{http.StatusLengthRequired, "MissingContentLength", "You must provide the x-amz-decoded-content-length header"}
		}
		b.size = n
		if p != streamingSigned {
			for _, name := range strings.Split(strings.ToLower(h.Get("X-Amz-Trailer")), ",") {
				if name = strings.TrimSpace(name); name == "" {
					continue
				}
				c := &check{name: name, h: newChecksum(name), bad: badChecksum(name)}
				if c.h == nil || !strings.HasPrefix(name, checksumPrefix) {
					return nil, notImplemented("trailer " + name)
				}
				b.checks = append(b.checks, c)
			}
		}
	default:
		want, err := hex.DecodeString(p)
		if strings.HasPrefix(p, "STREAMING-") {
			return nil, notImplemented("x-amz-content-sha256: " + p)
		}
		if err != nil || len(want) != sha256.Size {
			return nil, invalid("x-amz-content-sha256 must be UNSIGNED-PAYLOAD, a STREAMING- value or a valid sha256 value")
		}
		hashed = true
		b.src = raw
		b.checks = append(b.checks, &check{h: sha256.New(), want: want, bad: &s3Error{http.StatusBadRequest, "XAmzContentSHA256Mismatch",
			"The provided 'x-amz-content-sha256' header does not match what was computed"}})
	}
	if v := h.Get("Content-Md5"); v != "" {
		want, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(want) != md5.Size {
			return nil, &s3Error{http.StatusBadRequest, "InvalidDigest", "The Content-MD5 you specified is not valid"}
		}
		b.checks = append(b.checks, &check{h: md5.New(), want: want, bad: badChecksum("Content-MD5")})
	}
	if withChecksums {
		l, err := checksums(h)
		if err != nil {
			return nil, err
		}
		for _, c := range l {
			if hashed && c.name == checksumPrefix+"sha256" { // no need to compute it twice
				if !bytes.Equal(c.want, b.checks[0].want) {
					return nil, c.bad
				}
				b.checks[0].name = c.name // for echo
				continue
			}
			b.checks = append(b.checks, c)
		}
	}
	return b, nil
}

func (b *body) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.src.Read(p)
	for _, c := range b.checks {
		c.h.Write(p[:n])
	}
	b.n += int64(n)
	switch {
	case b.size >= 0 && b.n > b.size:
		err = errIncomplete
	case err == io.EOF:
		err = b.finish()
	case err != nil:
		var se *s3Error
		switch {
		case errors.As(err, &se):
		case errors.Is(err, os.ErrDeadlineExceeded):
			err = &s3Error{http.StatusBadRequest, "RequestTimeout", "Your socket connection to the server was not read from or written to within the timeout period"}
		default:
			// Never io.ErrUnexpectedEOF as it is: io.ReadFull and those who
			// use it take that for a proper end.
			err = fmt.Errorf("%w (%v)", errIncomplete, err)
		}
	}
	b.err = err
	return n, err
}

func (b *body) finish() error {
	if b.size >= 0 && b.n != b.size {
		return errIncomplete
	}
	declared := 0
	for _, c := range b.checks {
		if c.want == nil {
			v, ok := b.chunked.trailers[c.name]
			want, err := base64.StdEncoding.DecodeString(v)
			if !ok || err != nil {
				return errTrailer
			}
			c.want = want
			declared++
		}
		if !bytes.Equal(c.h.Sum(nil), c.want) {
			return c.bad
		}
	}
	if b.chunked != nil && declared != len(b.chunked.trailers) {
		return errTrailer // one that wasn't announced
	}
	return io.EOF
}

// echo repeats the checksums that were checked, as S3 does.
func (b *body) echo(h http.Header) {
	for _, c := range b.checks {
		if c.name != "" {
			h.Set(c.name, base64.StdEncoding.EncodeToString(c.want))
		}
	}
}

// idle is how long a client may neither send nor take anything.
const idle = time.Minute

type idleReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (i *idleReader) Read(p []byte) (int, error) {
	i.rc.SetReadDeadline(time.Now().Add(idle)) // not all writers can: then the server's own limits hold
	n, err := i.r.Read(p)
	if err != nil {
		// The server goes on reading, to notice a client that leaves.
		i.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

type idleWriter struct {
	http.ResponseWriter
	rc     *http.ResponseController
	status int
}

func (w *idleWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *idleWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *idleWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.rc.SetWriteDeadline(time.Now().Add(idle))
	return w.ResponseWriter.Write(p)
}
