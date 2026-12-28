// Derived from Knot Pro (internal/filestore/s3), copyright Paul Arlott.

package s3

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"strconv"
	"strings"
)

var (
	errChunkSignature = &s3Error{http.StatusForbidden, "SignatureDoesNotMatch", "The signature of a chunk of the body does not match"}
	errChunkFormat    = &s3Error{http.StatusBadRequest, "InvalidRequest", "The aws-chunked body is malformed"}
	errTrailer        = &s3Error{http.StatusBadRequest, "MalformedTrailerError", "The request contained trailing data that was not well-formed or did not conform to our published schema"}
)

// chunkedReader decodes an aws-chunked request body. Each chunk is
//
//	<hex-size>[;chunk-signature=<sig>]\r\n<data>\r\n
//
// ending with one of size zero, then trailing headers if there are any. With a
// key, every chunk's signature is checked against the one before it, starting
// from the request's. Data is returned before its chunk's signature has been
// checked: nothing may be done with it before io.EOF.
type chunkedReader struct {
	r        *bufio.Reader
	key      []byte
	sr       *sigRequest
	prev     string
	trailers map[string]string // complete at io.EOF
	signedT  bool              // trailers have a signature of their own

	left int64 // of this chunk
	sig  string
	sum  hash.Hash
	err  error
}

func newChunkedReader(body io.Reader, key []byte, sr *sigRequest) *chunkedReader {
	return &chunkedReader{r: bufio.NewReaderSize(body, 64<<10), key: key, sr: sr, prev: strings.ToLower(sr.Signature),
		signedT: sr.PayloadHash == streamingSignedT, trailers: map[string]string{}, sum: sha256.New()}
}

// line reads one line, which must fit the buffer.
func (c *chunkedReader) line() (string, error) {
	b, err := c.r.ReadSlice('\n')
	switch {
	case err == bufio.ErrBufferFull:
		return "", errChunkFormat
	case err == io.EOF && len(b) > 0:
		return "", io.ErrUnexpectedEOF
	case err != nil:
		return "", err
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

func short(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (c *chunkedReader) check(kind, what, sig string) error {
	if !signed(c.key, kind+"\n"+c.sr.AmzDate+"\n"+c.sr.scope()+"\n"+c.prev+"\n"+what, sig) {
		return errChunkSignature
	}
	c.prev = strings.ToLower(sig)
	return nil
}

func (c *chunkedReader) endChunk() error {
	if c.key == nil {
		return nil
	}
	return c.check(algorithm+"-PAYLOAD", emptySHA256+"\n"+hex.EncodeToString(c.sum.Sum(nil)), c.sig)
}

func (c *chunkedReader) startChunk() error {
	header, err := c.line()
	if err != nil {
		return short(err)
	}
	size, ext, _ := strings.Cut(header, ";")
	n, err := strconv.ParseUint(strings.TrimSpace(size), 16, 62)
	if err != nil {
		return errChunkFormat
	}
	c.sig = ""
	if v, ok := strings.CutPrefix(strings.TrimSpace(ext), "chunk-signature="); ok {
		c.sig = v
	}
	c.sum.Reset()
	c.left = int64(n)
	if n > 0 {
		return nil
	}
	if err := c.endChunk(); err != nil {
		return err
	}
	if err := c.readTrailers(); err != nil {
		return err
	}
	return io.EOF
}

// readTrailers reads to the end of the body. Clients differ in where they put
// empty lines, so those are skipped.
func (c *chunkedReader) readTrailers() error {
	var canonical strings.Builder
	signature := ""
	for {
		l, err := c.line()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if l == "" {
			continue
		}
		k, v, ok := strings.Cut(l, ":")
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if !ok || len(c.trailers) > 8 || signature != "" {
			return errTrailer
		}
		if k == "x-amz-trailer-signature" {
			signature = v
			continue
		}
		c.trailers[k] = v
		canonical.WriteString(k + ":" + v + "\n")
	}
	if c.key != nil && c.signedT {
		return c.check(algorithm+"-TRAILER", sha256Hex(canonical.String()), signature)
	}
	return nil
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.err == nil && c.left == 0 {
		c.err = c.startChunk()
	}
	if c.err != nil || len(p) == 0 {
		return 0, c.err
	}
	n, err := c.r.Read(p[:min(int64(len(p)), c.left)])
	if c.key != nil {
		c.sum.Write(p[:n])
	}
	c.left -= int64(n)
	if c.err = short(err); c.err == nil && c.left == 0 {
		if l, err := c.line(); err != nil {
			c.err = short(err)
		} else if l != "" {
			c.err = errChunkFormat
		} else {
			c.err = c.endChunk()
		}
	}
	return n, c.err
}
