// Derived from Knot Pro (internal/filestore/s3), copyright Paul Arlott.

package s3

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// tries is how often something is begun anew because the file it reads changed.
const tries = 5

// same says whether a file still has the content it had. Being replaced or
// removed changes the version but not the content, and a removed file can be
// read on. Any change to the content takes away an ETag that S3 stored.
func same(was, now *meta.Inode) bool {
	return was.Version == now.Version || was.Size == now.Size && (was.ETag == now.ETag || was.Tag() == now.Tag()) && was.Mtime == now.Mtime
}

// moved says whether err means that what was being read has changed or gone, so
// that looking it up again gives a new answer.
func moved(err error) bool {
	c := meta.CodeOf(err)
	return c == meta.Changed || c == meta.Stale
}

// tagIn says whether an If-Match or If-None-Match header has a tag in it.
func tagIn(header, tag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), "W/")
		if t == "*" || strings.Trim(t, `"`) == tag {
			return true
		}
	}
	return false
}

// conditions checks If-Match and its like, with prefix those about the source
// of a copy. It returns the status to answer with, 0 to go on.
func conditions(h http.Header, prefix string, i *meta.Inode) int {
	mtime := time.Unix(0, i.Mtime).Truncate(time.Second)
	date := func(name string) (time.Time, bool) {
		t, err := http.ParseTime(h.Get(prefix + name))
		return t, err == nil
	}
	if v := h.Get(prefix + "If-Match"); v != "" {
		if !tagIn(v, i.Tag()) {
			return http.StatusPreconditionFailed
		}
	} else if t, ok := date("If-Unmodified-Since"); ok && mtime.After(t) {
		return http.StatusPreconditionFailed
	}
	if v := h.Get(prefix + "If-None-Match"); v != "" {
		if tagIn(v, i.Tag()) {
			return http.StatusNotModified
		}
	} else if t, ok := date("If-Modified-Since"); ok && !mtime.After(t) {
		return http.StatusNotModified
	}
	return 0
}

// parseRange reads a Range header. ok is false for what is to be ignored: more
// than one range, or something else altogether.
func parseRange(v string, size int64) (off, length int64, ok bool, err error) {
	v, ok = strings.CutPrefix(v, "bytes=")
	a, b, dash := strings.Cut(strings.TrimSpace(v), "-")
	if !ok || !dash {
		return 0, size, false, nil
	}
	first, err1 := strconv.ParseUint(a, 10, 63)
	last, err2 := strconv.ParseUint(b, 10, 63)
	switch {
	case a == "" && err2 == nil: // the last so many
		length = min(int64(last), size)
		off = size - length
	case err1 == nil && b == "":
		off, length = int64(first), size-int64(first)
	case err1 == nil && err2 == nil && last >= first:
		off, length = int64(first), min(int64(last), size-1)-int64(first)+1
	default:
		return 0, size, false, nil
	}
	if length <= 0 {
		return 0, 0, true, errInvalidRange
	}
	return off, length, true, nil
}

// get answers GET and HEAD for an object.
// path finds an object that the user may do something with.
func (rq *request) path(bucket, key string, need uint32) (*meta.Inode, error) {
	return rq.s.c.PathFor(rq.ctx, &meta.QPath{Bucket: bucket, Path: key, By: rq.user.Who(), Need: need})
}

func (rq *request) get() error {
	c, h := rq.s.c, rq.w.Header()
	version, err := rq.version()
	if err != nil {
		return err
	}
	for try := 1; ; try++ {
		i, err := rq.lookup(rq.bucket, rq.object, version, meta.MayRead)
		if err != nil {
			return err
		}
		rq.versionHeader(i)
		cs, err := c.FileChunk(rq.ctx, i)
		if err != nil {
			return err
		}
		size := int64(i.Size)
		if i.Kind != meta.File {
			size = 0
		}
		switch conditions(rq.r.Header, "", i) {
		case http.StatusPreconditionFailed:
			return errPrecondition
		case http.StatusNotModified:
			objectHeaders(h, i)
			rq.w.WriteHeader(http.StatusNotModified)
			return nil
		}
		off, length, status := int64(0), size, http.StatusOK
		contentRange := ""
		if rq.q.Has("partNumber") {
			// The sizes of parts aren't kept: every object is of one.
			n, err := rq.partNumber()
			switch {
			case err != nil:
				return err
			case rq.r.Header.Get("Range") != "":
				return &s3Error{http.StatusBadRequest, "InvalidRequest", "Cannot specify both Range header and partNumber query parameter"}
			case n > 1:
				return &s3Error{http.StatusRequestedRangeNotSatisfiable, "InvalidPartNumber", "The requested partnumber is not satisfiable"}
			case size > 0:
				status, contentRange = http.StatusPartialContent, fmt.Sprintf("bytes 0-%d/%d", size-1, size)
			}
		} else if v := rq.r.Header.Get("Range"); v != "" && rq.ifRange(i) {
			var ok bool
			if off, length, ok, err = parseRange(v, size); err != nil {
				h.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
				return err
			}
			if ok {
				status = http.StatusPartialContent
				contentRange = "bytes " + strconv.FormatInt(off, 10) + "-" + strconv.FormatInt(off+length-1, 10) + "/" + strconv.FormatInt(size, 10)
			}
		}
		// The first of the content is read before the answer is begun, so that
		// what goes wrong by then can still be said, or put right.
		var first []byte
		var rest io.ReadCloser
		if rq.r.Method != http.MethodHead && length > 0 {
			first, rest, err = rq.open(i, off, length, int64(cs))
			if moved(err) && try < tries {
				continue
			}
			if err != nil {
				return err
			}
		}
		objectHeaders(h, i)
		if contentRange != "" {
			h.Set("Content-Range", contentRange)
		}
		h.Set("Content-Length", strconv.FormatInt(length, 10))
		for k := range rq.q {
			if name, ok := strings.CutPrefix(k, "response-"); ok && rq.q.Get(k) != "" {
				h.Set(name, rq.q.Get(k))
			}
		}
		rq.w.WriteHeader(status)
		if first == nil {
			return nil
		}
		if rest != nil {
			defer rest.Close()
		}
		rq.send(i, first, rest, length)
		return nil
	}
}

// ifRange says whether If-Range, if there, lets a range be answered.
func (rq *request) ifRange(i *meta.Inode) bool {
	v := rq.r.Header.Get("If-Range")
	if v == "" {
		return true
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Unix(0, i.Mtime).Truncate(time.Second).Equal(t)
	}
	return strings.Trim(v, `"`) == i.Tag()
}

const sendSize = 128 << 10

// open reads the beginning of a part of a file, and all of it when it is
// within one chunk: then rest is nil, and first is known to be of i.
func (rq *request) open(i *meta.Inode, off, length, cs int64) (first []byte, rest io.ReadCloser, err error) {
	if off/cs == (off+length-1)/cs {
		b := make([]byte, length)
		n, now, err := rq.s.c.ReadAt(rq.ctx, i.Ino, b, off)
		if err != nil && err != io.EOF {
			return nil, nil, err
		}
		if !same(i, now) || int64(n) != length {
			return nil, nil, meta.Err(meta.Changed)
		}
		return b, nil, nil
	}
	rest = rq.s.c.Reader(rq.ctx, i, off, length)
	b := make([]byte, min(sendSize, length-1)) // at least one byte stays for after the check in send
	if _, err := io.ReadFull(rest, b); err != nil {
		rest.Close()
		return nil, nil, err
	}
	return b, rest, nil
}

// send writes the content after the headers. If it can't be written as
// promised the connection is broken, which is all that can be said by then.
func (rq *request) send(i *meta.Inode, b []byte, rest io.Reader, length int64) {
	broken := func(err error) {
		if rq.ctx.Err() == nil {
			rq.s.log.Warn("S3 answer broken off", "path", rq.r.URL.Path, "error", err)
		}
		panic(http.ErrAbortHandler)
	}
	left := length - int64(len(b))
	if _, err := rq.w.Write(b); err != nil {
		broken(err)
	}
	b = b[:cap(b)]
	for left > 0 {
		n, err := io.ReadFull(rest, b[:min(int64(len(b)), left)])
		if err != nil {
			broken(err)
		}
		if left -= int64(n); left == 0 {
			// Before the client gets the last of it: the reader doesn't notice
			// a file that was changed and then removed.
			now, err := rq.s.c.Inode(rq.ctx, i.Ino)
			if err == nil && !same(i, now) {
				err = meta.Err(meta.Changed)
			}
			if err != nil {
				broken(err)
			}
		}
		if _, err := rq.w.Write(b[:n]); err != nil {
			broken(err)
		}
	}
}

// writeConditions reads the conditions on what an object replaces.
func (rq *request) writeConditions(p *meta.PutObject) error {
	h := rq.r.Header
	if v := h.Get("If-None-Match"); v != "" {
		if strings.TrimSpace(v) != "*" {
			return notImplemented("If-None-Match with anything but * when writing")
		}
		p.IfAbsent = true
	}
	v, err := oneTag(h.Get("If-Match"))
	if err != nil {
		return err
	}
	p.IfMatch = v
	if h.Get("If-Modified-Since") != "" || h.Get("If-Unmodified-Since") != "" {
		return notImplemented("If-Modified-Since and If-Unmodified-Since when writing")
	}
	if strings.HasSuffix(rq.object, "/") && (p.IfAbsent || p.IfMatch != "") {
		return notImplemented("conditions when writing a folder")
	}
	return nil
}

func oneTag(v string) (string, error) {
	v = strings.TrimSpace(v)
	t := strings.Trim(v, `"`)
	if v != "" && (t == "" || strings.ContainsAny(t, `*,"`)) {
		return "", notImplemented("If-Match with anything but one ETag when writing")
	}
	return t, nil
}

// name gives the object's key what was built, and drops that if it can't.
func (rq *request) name(p *meta.PutObject, b *client.Built) (*meta.Inode, error) {
	p.Bucket, p.Path, p.Inherit, p.By = rq.bucket, rq.object, true, rq.user.Who()
	i, err := rq.s.c.Put(rq.ctx, p, b)
	if p.Upload != "" && p.IfMatch == "" && meta.CodeOf(err) == meta.NoEntry {
		err = errNoSuchUpload // aborted meanwhile
	}
	if err != nil {
		rq.s.c.Discard(b) // nothing happens to one that was named after all
		if meta.CodeOf(err) == meta.Changed && (p.IfAbsent || p.IfMatch != "") {
			err = errPrecondition
		}
		return nil, err
	}
	return i, nil
}

func (rq *request) put() error {
	if err := checkKey(rq.object); err != nil {
		return err
	}
	p := &meta.PutObject{}
	err := rq.writeConditions(p)
	if err != nil {
		return err
	}
	if p.Lock, err = rq.requestLock(); err != nil {
		return err
	}
	if p.Tags, err = headerTags(rq.r.Header.Get(hTags)); err != nil {
		return err
	}
	if p.Attrs, err = requestAttrs(rq.r.Header); err != nil {
		return err
	}
	content, err := rq.body(true)
	if err != nil {
		return err
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	if p.Lock != nil && b.Lock == nil {
		return errLockBucket
	}
	if p.IfAbsent && rq.r.Header.Get("Expect") != "" {
		// The client waits to hear whether to send it at all. What counts is
		// still decided at the end.
		if _, err := rq.path(rq.bucket, rq.object, 0); err == nil {
			return errPrecondition
		}
	}
	built, err := rq.s.c.Build(rq.ctx, b, client.Sized(content, content.size), false)
	if err != nil {
		return err
	}
	if strings.HasSuffix(rq.object, "/") && built.Size > 0 {
		rq.s.c.Discard(built)
		return invalid("A key ending in / is a folder and can't have content")
	}
	p.ETag = built.ETag()
	i, err := rq.name(p, built)
	if err != nil {
		return err
	}
	content.echo(rq.w.Header())
	rq.w.Header().Set("Etag", quote(i.Tag()))
	if v := versionOf(b, i); v != "" {
		rq.w.Header().Set(hVersion, v)
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

// versionOf is what the answer to a write says of what was written, "" for nothing.
func versionOf(b *meta.Bucket, i *meta.Inode) string {
	if b.Versioning == meta.Unversioned {
		return ""
	}
	return i.VersionID()
}

func (rq *request) delete() error {
	if err := checkKey(rq.object); err != nil {
		return err
	}
	tag, err := oneTag(rq.r.Header.Get("If-Match"))
	if err != nil {
		return err
	}
	version, err := rq.version()
	if err != nil {
		return err
	}
	bypass, err := rq.bypass()
	if err != nil {
		return err
	}
	g, err := rq.remove(rq.object, version, tag, bypass)
	if err != nil {
		return err
	}
	if g.Version != "" {
		rq.w.Header().Set(hVersion, g.Version)
	}
	if g.Marker {
		rq.w.Header().Set(hMarker, "true")
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (rq *request) remove(key, version, tag string, bypass bool) (*meta.Gone, error) {
	g, err := rq.s.c.RemoveVersion(rq.ctx, &meta.RemoveObject{Bucket: rq.bucket, Path: key, Version: version, IfMatch: tag, By: rq.user.Who(), Bypass: bypass})
	if meta.CodeOf(err) == meta.Changed {
		return nil, errPrecondition
	}
	return g, err
}

func (rq *request) deleteObjects() error {
	// Each object is asked about. Whom nothing could let in isn't read any further.
	if p, err := rq.s.policy(rq.ctx, rq.bucket); err != nil {
		return err
	} else if p == nil && !rq.user.May(rq.bucket, true) {
		return errAccessDenied
	}
	var in struct {
		XMLName xml.Name `xml:"Delete"`
		Quiet   bool
		Objects []struct {
			Key, VersionId, ETag   string
			Size, LastModifiedTime string
		} `xml:"Object"`
	}
	if err := rq.readXML(&in, true, false); err != nil {
		return err
	}
	if len(in.Objects) == 0 || len(in.Objects) > 1000 {
		return errMalformedXML
	}
	if _, err := rq.s.c.Bucket(rq.ctx, rq.bucket); err != nil {
		return err
	}
	bypass, err := rq.bypass()
	if err != nil {
		return err
	}
	return rq.slow(func() (any, error) {
		errs, gone := make([]error, len(in.Objects)), make([]*meta.Gone, len(in.Objects))
		var wg sync.WaitGroup
		slots := make(chan struct{}, 16)
		for n, o := range in.Objects {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				if errs[n] = checkKey(o.Key); errs[n] != nil {
					return
				}
				if o.VersionId != "" && !meta.ValidVersion(o.VersionId) {
					errs[n] = errNoSuchVersion
					return
				}
				tag, err := oneTag(o.ETag)
				if err == nil && o.Size+o.LastModifiedTime != "" {
					err = notImplemented("Size and LastModifiedTime as conditions") // not ignored: it would be deleted
				}
				if err == nil {
					err = rq.may(write, ofVersion("DeleteObject", o.VersionId), rq.bucket, o.Key)
				}
				if err == nil && bypass {
					err = rq.may(admin, "BypassGovernanceRetention", rq.bucket, o.Key)
				}
				if err == nil {
					gone[n], err = rq.remove(o.Key, o.VersionId, tag, bypass)
				}
				errs[n] = err
			})
		}
		wg.Wait()
		type deleted struct {
			Key                   string
			VersionId             string `xml:",omitempty"`
			DeleteMarker          bool   `xml:",omitempty"`
			DeleteMarkerVersionId string `xml:",omitempty"`
		}
		type failed struct {
			Key, Code, Message string
			VersionId          string `xml:",omitempty"`
		}
		out := struct {
			XMLName xml.Name  `xml:"DeleteResult"`
			Xmlns   string    `xml:"xmlns,attr"`
			Deleted []deleted `xml:"Deleted"`
			Errors  []failed  `xml:"Error"`
		}{Xmlns: xmlns}
		for n, o := range in.Objects {
			if errs[n] != nil {
				se := mapError(errs[n])
				rq.logError(se, errs[n])
				out.Errors = append(out.Errors, failed{o.Key, se.Code, se.Message, o.VersionId})
			} else if !in.Quiet {
				d := deleted{Key: o.Key, VersionId: o.VersionId}
				if gone[n].Marker {
					d.DeleteMarker, d.DeleteMarkerVersionId = true, gone[n].Version
				}
				out.Deleted = append(out.Deleted, d)
			}
		}
		return out, nil
	})
}

// ---- copies

type source struct{ bucket, key, version string }

// source reads x-amz-copy-source and checks that the user may read it.
func (rq *request) source() (s source, err error) {
	v, version, _ := strings.Cut(rq.r.Header.Get("X-Amz-Copy-Source"), "?")
	if version != "" {
		id, ok := strings.CutPrefix(version, "versionId=")
		if !ok || !meta.ValidVersion(id) {
			return s, errVersionID
		}
		s.version = id
	}
	if v, err = url.PathUnescape(v); err != nil {
		return s, invalid("x-amz-copy-source isn't properly encoded")
	}
	s.bucket, s.key, _ = strings.Cut(strings.TrimPrefix(v, "/"), "/")
	if s.bucket == "" || s.key == "" {
		return s, invalid("x-amz-copy-source must name the source bucket and key")
	}
	return s, rq.may(read, ofVersion("GetObject", s.version), s.bucket, s.key)
}

// find looks the source up and checks the conditions on it.
func (rq *request) find(s source) (*meta.Inode, error) {
	i, err := rq.lookup(s.bucket, s.key, s.version, meta.MayRead)
	if _, ok := err.(*markerError); ok {
		return nil, &s3Error{http.StatusBadRequest, "InvalidRequest", "The source of a copy request may not specifically refer to a delete marker by version id"}
	}
	if err != nil && rq.hides(s.bucket, err) {
		return nil, errAccessDenied
	}
	if meta.CodeOf(err) == meta.NoEntry {
		return nil, errNoSuchKey // of the source, whatever is said about a marker
	}
	if err != nil {
		return nil, err
	}
	if conditions(rq.r.Header, "X-Amz-Copy-Source-", i) != 0 {
		return nil, errPrecondition
	}
	return i, nil
}

// still fails unless a file has the content it had, dropping what was made of it.
func (rq *request) still(i *meta.Inode, b *client.Built) error {
	now, err := rq.s.c.Inode(rq.ctx, i.Ino)
	if err == nil && !same(i, now) {
		err = meta.Err(meta.Changed)
	}
	if err != nil {
		rq.s.c.Discard(b)
	}
	return err
}

type copyResult struct {
	XMLName      xml.Name
	Xmlns        string `xml:"xmlns,attr"`
	LastModified string
	ETag         string
}

func (rq *request) copy() error {
	if err := checkKey(rq.object); err != nil {
		return err
	}
	src, err := rq.source()
	if err != nil {
		return err
	}
	var attrs *meta.Attrs // of the request, nil to copy them
	switch v := rq.r.Header.Get("X-Amz-Metadata-Directive"); strings.ToUpper(v) {
	case "", "COPY":
	case "REPLACE":
		a, err := requestAttrs(rq.r.Header)
		if err != nil {
			return err
		}
		attrs = &a
	default:
		return invalid("Unknown metadata directive")
	}
	replaceTags, err := tagsDirective(rq.r.Header)
	if err != nil {
		return err
	}
	if attrs == nil && !replaceTags && src == (source{rq.bucket, rq.object, ""}) {
		return &s3Error{http.StatusBadRequest, "InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata"}
	}
	var cond meta.PutObject
	if err := rq.writeConditions(&cond); err != nil {
		return err
	}
	if cond.Lock, err = rq.requestLock(); err != nil {
		return err
	}
	if cond.Tags, err = headerTags(rq.r.Header.Get(hTags)); err != nil {
		return err
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	if cond.Lock != nil && b.Lock == nil {
		return errLockBucket
	}
	return rq.slow(func() (any, error) {
		for try := 1; ; try++ {
			i, si, err := rq.copyOnce(b, src, attrs, replaceTags, cond)
			if moved(err) && try < tries {
				continue
			}
			if err != nil {
				return nil, err
			}
			return answered{copyResult{xml.Name{Local: "CopyObjectResult"}, xmlns, s3Time(i.Mtime), quote(i.Tag())},
				map[string]string{hVersion: versionOf(b, i), hCopied: src.id(si)}}, nil
		}
	})
}

const hCopied = "X-Amz-Copy-Source-Version-Id"

// id is what an answer says of the version that was copied.
func (s source) id(i *meta.Inode) string {
	if s.version == "" && i.Ver == 0 {
		return ""
	}
	return i.VersionID()
}

func (rq *request) copyOnce(b *meta.Bucket, src source, attrs *meta.Attrs, replaceTags bool, p meta.PutObject) (made, si *meta.Inode, err error) {
	c := rq.s.c
	if si, err = rq.find(src); err != nil {
		return nil, nil, err
	}
	itself := src == (source{rq.bucket, rq.object, ""})
	if itself && (p.IfAbsent || p.IfMatch != "" && p.IfMatch != si.Tag()) {
		return nil, nil, errPrecondition
	}
	if !replaceTags && len(si.Tags) > 0 {
		if err := rq.may(read, ofVersion("GetObjectTagging", src.version), src.bucket, src.key); err != nil {
			return nil, nil, err
		}
		if err := rq.may(write, "PutObjectTagging", rq.bucket, rq.object); err != nil {
			return nil, nil, err
		}
		p.Tags = si.Tags
	}
	if attrs != nil {
		p.Attrs = *attrs
	} else {
		m := si.Meta
		if m == nil {
			m = map[string]string{}
		}
		p.Attrs = meta.Attrs{UID: &si.UID, GID: &si.GID, Mtime: &si.Mtime, Type: &si.Type, Meta: m}
		if (si.Kind == meta.Dir) == strings.HasSuffix(rq.object, "/") {
			p.Attrs.Mode = &si.Mode
		}
	}
	if itself && !replaceTags && b.Versioning == meta.Unversioned && (len(p.Attrs.Meta) > 0 || len(si.Meta) == 0) {
		// Only the attributes change, and the file keeps its number. SetAttr
		// can't take all metadata away, so that is left to a copy.
		if p.Attrs.Mtime == nil {
			now := time.Now().UnixNano()
			p.Attrs.Mtime = &now
		}
		made, err = c.SetAttr(rq.ctx, &meta.SetAttr{Ino: si.Ino, Attrs: p.Attrs, IfVersion: si.Version, By: rq.user.Who()})
		return made, si, err
	}

	var built *client.Built
	if si.Kind == meta.Dir || si.Size == 0 {
		if built, err = c.Build(rq.ctx, b, bytes.NewReader(nil), false); err != nil {
			return nil, nil, err
		}
		p.ETag = built.ETag()
	} else {
		if strings.HasSuffix(rq.object, "/") {
			return nil, nil, invalid("A key ending in / is a folder and can't have content")
		}
		if built, err = c.Join(rq.ctx, b, []uint64{si.Ino}); err != nil {
			return nil, nil, err
		}
		p.ETag = si.ETag // with none it gets one of its own
	}
	if err := rq.still(si, built); err != nil {
		return nil, nil, err
	}
	made, err = rq.name(&p, built)
	return made, si, err
}
