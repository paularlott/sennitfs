// Derived from Knot Pro (internal/filestore/s3), copyright Paul Arlott.

package s3

import (
	"bytes"
	"cmp"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

const maxParts = 10000

func (rq *request) startUpload() error {
	if err := checkKey(rq.object); err != nil {
		return err
	}
	if strings.HasSuffix(rq.object, "/") {
		return invalid("A key ending in / is a folder and can't have content")
	}
	typ, m, err := requestMeta(rq.r.Header)
	if err != nil {
		return err
	}
	if _, err := toAttrs(typ, m); err != nil { // sooner than after all parts
		return err
	}
	lock, err := rq.requestLock()
	if err != nil {
		return err
	}
	tags, err := headerTags(rq.r.Header.Get(hTags))
	if err != nil {
		return err
	}
	if lock != nil {
		if b, err := rq.s.c.Bucket(rq.ctx, rq.bucket); err != nil {
			return err
		} else if b.Lock == nil {
			return errLockBucket
		}
	}
	b := make([]byte, 16)
	rand.Read(b)
	id := hex.EncodeToString(b)
	if err := rq.s.c.StartUpload(rq.ctx, &meta.StartUpload{ID: id, Bucket: rq.bucket, Path: rq.object, Type: typ, Meta: m, User: rq.user.Name, Key: rq.user.Key, By: rq.user.Who(), Tags: tags, Lock: lock}); err != nil {
		return err
	}
	for _, k := range []string{"X-Amz-Checksum-Algorithm", "X-Amz-Checksum-Type"} {
		if v := rq.r.Header.Get(k); v != "" {
			rq.w.Header().Set(k, v)
		}
	}
	return rq.xml(http.StatusOK, struct {
		XMLName               xml.Name `xml:"InitiateMultipartUploadResult"`
		Xmlns                 string   `xml:"xmlns,attr"`
		Bucket, Key, UploadId string
	}{Xmlns: xmlns, Bucket: rq.bucket, Key: rq.object, UploadId: id})
}

// upload finds the upload a request names. Its id alone doesn't give access: it
// has to be one for this bucket and key.
func (rq *request) upload(parts bool) (*meta.UploadReply, error) {
	u, err := rq.s.c.Upload(rq.ctx, rq.q.Get("uploadId"), parts)
	if err != nil {
		return nil, noUpload(err)
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return nil, err
	}
	if u.Bucket != rq.bucket || u.Upload.Path != rq.object || !rq.sees(b, u.Upload) {
		return nil, errNoSuchUpload
	}
	return u, nil
}

// sees says whether an upload is the user's business. In a bucket that goes by
// owner and mode only their own are, as others' folders may be closed to them.
func (rq *request) sees(b *meta.Bucket, u *meta.Upload) bool {
	return !b.Posix || rq.user.Admin || u.Key == rq.user.Key
}

func noUpload(err error) error {
	if c := meta.CodeOf(err); c == meta.NoEntry || c == meta.NoBucket {
		return errNoSuchUpload
	}
	return err
}

func (rq *request) partNumber() (int, error) {
	n, err := strconv.Atoi(rq.q.Get("partNumber"))
	if err != nil || n < 1 || n > maxParts {
		return 0, invalid("Part number must be an integer between 1 and 10000, inclusive")
	}
	return n, nil
}

// record makes what was built a part of the upload.
func (rq *request) record(n int, b *client.Built) error {
	err := rq.s.c.PutPart(rq.ctx, rq.q.Get("uploadId"), meta.Part{N: n, Ino: b.Ino, Size: uint64(b.Size), ETag: b.ETag()})
	var u *client.Unknown
	if err != nil && !errors.As(err, &u) {
		// When it isn't known, it may be a part by now, and a part has to stay
		// readable. If it isn't one the masters drop it in time.
		rq.s.c.Discard(b)
	}
	return noUpload(err)
}

func (rq *request) putPart() error {
	n, err := rq.partNumber()
	if err != nil {
		return err
	}
	content, err := rq.body(true)
	if err != nil {
		return err
	}
	if _, err := rq.upload(false); err != nil {
		return err
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	built, err := rq.s.c.Build(rq.ctx, b, client.Sized(content, content.size), true)
	if err != nil {
		return err
	}
	if err := rq.record(n, built); err != nil {
		return err
	}
	content.echo(rq.w.Header())
	rq.w.Header().Set("Etag", quote(built.ETag()))
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

func (rq *request) copyPart() error {
	n, err := rq.partNumber()
	if err != nil {
		return err
	}
	src, err := rq.source()
	if err != nil {
		return err
	}
	if _, err := rq.upload(false); err != nil {
		return err
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	return rq.slow(func() (any, error) {
		for try := 1; ; try++ {
			built, err := rq.copyPartOnce(b, src)
			if moved(err) && try < tries {
				continue
			}
			if err != nil {
				return nil, err
			}
			if err := rq.record(n, built); err != nil {
				return nil, err
			}
			return copyResult{xml.Name{Local: "CopyPartResult"}, xmlns, s3Time(time.Now().UnixNano()), quote(built.ETag())}, nil
		}
	})
}

// copyPartOnce reads the source even where its chunks could be shared, for the
// MD5 that is the part's ETag. Chunks that come out equal aren't sent again.
func (rq *request) copyPartOnce(b *meta.Bucket, src source) (*client.Built, error) {
	si, err := rq.find(src)
	if err != nil {
		return nil, err
	}
	off, length := int64(0), int64(si.Size)
	if v := rq.r.Header.Get("X-Amz-Copy-Source-Range"); v != "" {
		var first, last int64
		if n, err := fmt.Sscanf(v+"\n", "bytes=%d-%d\n", &first, &last); n != 2 || err != nil || first < 0 || last < first || last >= int64(si.Size) {
			return nil, invalid("x-amz-copy-source-range must be bytes=first-last, within the source object")
		}
		off, length = first, last-first+1
	}
	var r io.Reader = bytes.NewReader(nil)
	if length > 0 && si.Kind == meta.File {
		f := rq.s.c.Reader(rq.ctx, si, off, length)
		defer f.Close()
		r = f
	}
	built, err := rq.s.c.Build(rq.ctx, b, client.Sized(r, length), true)
	if err != nil {
		return nil, err
	}
	if err := rq.still(si, built); err != nil {
		return nil, err
	}
	return built, nil
}

type completed struct {
	PartNumber int
	ETag       string
}

// multiTag is the ETag of an object made of parts: the MD5 of their MD5s and
// how many there are.
func multiTag(parts []completed) (string, bool) {
	h := md5.New()
	for _, p := range parts {
		b, err := hex.DecodeString(strings.Trim(p.ETag, `"`))
		if err != nil || len(b) != md5.Size {
			return "", false
		}
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)) + "-" + strconv.Itoa(len(parts)), true
}

func (rq *request) completeUpload() error {
	var in struct {
		XMLName xml.Name    `xml:"CompleteMultipartUpload"`
		Parts   []completed `xml:"Part"`
	}
	// The checksum headers are of the object, not of this body.
	if err := rq.readXML(&in, false, false); err != nil {
		return err
	}
	if len(in.Parts) == 0 || len(in.Parts) > maxParts {
		return errMalformedXML
	}
	if !slices.IsSortedFunc(in.Parts, func(a, b completed) int { return cmp.Compare(a.PartNumber, b.PartNumber) }) {
		return errPartOrder
	}
	p := &meta.PutObject{Upload: rq.q.Get("uploadId")}
	if err := rq.writeConditions(p); err != nil {
		return err
	}
	tag, ok := multiTag(in.Parts)
	if !ok {
		return errInvalidPart
	}
	result := func(tag string) any {
		return struct {
			XMLName                     xml.Name `xml:"CompleteMultipartUploadResult"`
			Xmlns                       string   `xml:"xmlns,attr"`
			Location, Bucket, Key, ETag string
		}{Xmlns: xmlns, Location: rq.r.URL.EscapedPath(), Bucket: rq.bucket, Key: rq.object, ETag: quote(tag)}
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	u, err := rq.upload(true)
	if err == errNoSuchUpload {
		// Asked again by a client that didn't get the answer?
		if i, err := rq.path(rq.bucket, rq.object, meta.MayRead); err == nil && i.ETag == tag {
			if v := versionOf(b, i); v != "" {
				rq.w.Header().Set(hVersion, v)
			}
			return rq.xml(http.StatusOK, result(tag))
		}
	}
	if err != nil {
		return err
	}

	have := map[int]*meta.Part{}
	for n := range u.Parts {
		have[u.Parts[n].N] = &u.Parts[n]
	}
	var inos []uint64
	var size uint64
	for n, x := range in.Parts {
		if n > 0 && in.Parts[n-1].PartNumber == x.PartNumber {
			return errPartOrder
		}
		part := have[x.PartNumber]
		if part == nil || !strings.EqualFold(strings.Trim(x.ETag, `"`), part.ETag) {
			return errInvalidPart
		}
		inos = append(inos, part.Ino)
		size += part.Size
	}
	if v := rq.r.Header.Get("X-Amz-Mp-Object-Size"); v != "" && v != strconv.FormatUint(size, 10) {
		return &s3Error{http.StatusBadRequest, "InvalidRequest", "The x-amz-mp-object-size header isn't the size of the parts together"}
	}
	sums, err := rq.objectChecksums()
	if err != nil {
		return err
	}
	if p.Attrs, err = toAttrs(u.Upload.Type, u.Upload.Meta); err != nil {
		return err
	}
	p.Tags, p.Lock = u.Upload.Tags, u.Upload.Lock
	if p.Lock != nil && p.Lock.Until <= rq.s.now().UnixNano() {
		p.Lock.Retention = meta.Retention{} // it was over before the last part came
	}
	return rq.slow(func() (any, error) {
		built, err := rq.s.c.Join(rq.ctx, b, inos)
		if err != nil {
			return nil, err
		}
		if len(sums) > 0 {
			if err := rq.verify(built, sums); err != nil {
				rq.s.c.Discard(built)
				return nil, err
			}
		}
		p.ETag = tag
		i, err := rq.name(p, built)
		if err != nil {
			return nil, err
		}
		return answered{result(i.Tag()), map[string]string{hVersion: versionOf(b, i)}}, nil
	})
}

// objectChecksums returns the checksums of the whole object that a client sent.
// One made of the parts' checksums can't be checked, as those aren't kept.
func (rq *request) objectChecksums() ([]*check, error) {
	h := rq.r.Header
	if full := strings.EqualFold(h.Get("X-Amz-Checksum-Type"), "FULL_OBJECT"); !full && h.Get("X-Amz-Checksum-Crc64nvme") == "" {
		return nil, nil
	}
	return checksums(h)
}

func (rq *request) verify(b *client.Built, sums []*check) error {
	i, err := rq.s.c.Inode(rq.ctx, b.Ino)
	if err != nil {
		return err
	}
	if i.Size > 0 {
		r := rq.s.c.Reader(rq.ctx, i, 0, int64(i.Size))
		defer r.Close()
		var w []io.Writer
		for _, c := range sums {
			w = append(w, c.h)
		}
		if n, err := io.Copy(io.MultiWriter(w...), r); err != nil {
			return err
		} else if n != int64(i.Size) {
			return io.ErrUnexpectedEOF
		}
	}
	for _, c := range sums {
		if !bytes.Equal(c.h.Sum(nil), c.want) {
			return c.bad
		}
	}
	return nil
}

func (rq *request) abortUpload() error {
	if _, err := rq.upload(false); err != nil {
		return err
	}
	if err := rq.s.c.EndUpload(rq.ctx, rq.q.Get("uploadId")); err != nil {
		return noUpload(err)
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (rq *request) listParts() error {
	most, err := number(rq.q, "max-parts", 1000)
	if err != nil {
		return err
	}
	after, err := number(rq.q, "part-number-marker", maxParts)
	if err != nil {
		return err
	}
	if rq.q.Get("part-number-marker") == "" {
		after = 0
	}
	u, err := rq.upload(true)
	if err != nil {
		return err
	}
	type part struct {
		PartNumber         int
		LastModified, ETag string
		Size               uint64
	}
	out := struct {
		XMLName               xml.Name `xml:"ListPartsResult"`
		Xmlns                 string   `xml:"xmlns,attr"`
		Bucket, Key, UploadId string
		PartNumberMarker      int
		NextPartNumberMarker  int `xml:",omitempty"`
		MaxParts              int
		IsTruncated           bool
		Parts                 []part `xml:"Part"`
		Initiator, Owner      *owner
		StorageClass          string
	}{Xmlns: xmlns, Bucket: rq.bucket, Key: rq.object, UploadId: u.Upload.ID, PartNumberMarker: after, MaxParts: most,
		Initiator: &owner{u.Upload.User, u.Upload.User}, Owner: rq.owner(), StorageClass: "STANDARD"}
	for _, p := range u.Parts {
		if p.N <= after {
			continue
		}
		if len(out.Parts) == most {
			out.IsTruncated = most > 0
			break
		}
		out.Parts = append(out.Parts, part{p.N, s3Time(p.At), quote(p.ETag), p.Size})
		out.NextPartNumberMarker = p.N
	}
	return rq.xml(http.StatusOK, out)
}

func (rq *request) listUploads() error {
	q := rq.q
	most, err := number(q, "max-uploads", 1000)
	if err != nil {
		return err
	}
	enc, encoding, err := encoder(q)
	if err != nil {
		return err
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	l, err := rq.s.c.Uploads(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	slices.SortFunc(l, func(a, b *meta.Upload) int { return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.ID, b.ID)) })
	type upload struct {
		Key, UploadId, Initiated, StorageClass string
		Initiator, Owner                       *owner
	}
	prefix, key, id := q.Get("prefix"), q.Get("key-marker"), q.Get("upload-id-marker")
	out := struct {
		XMLName            xml.Name `xml:"ListMultipartUploadsResult"`
		Xmlns              string   `xml:"xmlns,attr"`
		Bucket             string
		KeyMarker          string
		UploadIdMarker     string
		NextKeyMarker      string `xml:",omitempty"`
		NextUploadIdMarker string `xml:",omitempty"`
		Prefix             string
		EncodingType       string `xml:",omitempty"`
		MaxUploads         int
		IsTruncated        bool
		Uploads            []upload `xml:"Upload"`
	}{Xmlns: xmlns, Bucket: rq.bucket, KeyMarker: enc(key), UploadIdMarker: id, Prefix: enc(prefix), EncodingType: encoding, MaxUploads: most}
	for _, u := range l {
		if !rq.sees(b, u) || !strings.HasPrefix(u.Path, prefix) || u.Path < key || u.Path == key && key != "" && (id == "" || u.ID <= id) {
			continue
		}
		if len(out.Uploads) == most {
			out.IsTruncated = most > 0
			break
		}
		by := &owner{u.User, u.User}
		out.Uploads = append(out.Uploads, upload{enc(u.Path), u.ID, s3Time(u.At), "STANDARD", by, by})
		out.NextKeyMarker, out.NextUploadIdMarker = enc(u.Path), u.ID
	}
	if !out.IsTruncated {
		out.NextKeyMarker, out.NextUploadIdMarker = "", ""
	}
	return rq.xml(http.StatusOK, out)
}
