package s3

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/paularlott/sennitfs/internal/meta"
)

const (
	metaPrefix  = "x-amz-meta-"
	maxMeta     = 2 << 10
	defaultType = "binary/octet-stream"
)

// kept are the headers S3 stores with an object besides its type and user
// metadata. They are among the metadata with a ":" in front, which no header's
// name can have.
var kept = []string{"cache-control", "content-disposition", "content-encoding", "content-language", "expires"}

// requestMeta reads what a request says about the object, as sent.
func requestMeta(h http.Header) (typ string, m map[string]string, err error) {
	m = map[string]string{}
	typ = h.Get("Content-Type")
	size := len(typ)
	for k, v := range h {
		if name, ok := strings.CutPrefix(strings.ToLower(k), metaPrefix); ok && name != "" {
			m[name] = strings.Join(v, ",")
		}
	}
	for _, k := range kept {
		v := strings.Join(h.Values(k), ",")
		if k == "content-encoding" { // aws-chunked is of the request, not of the object
			l := slices.DeleteFunc(strings.Split(v, ","), func(e string) bool { return strings.EqualFold(strings.TrimSpace(e), "aws-chunked") })
			v = strings.TrimSpace(strings.Join(l, ","))
		}
		if v != "" {
			m[":"+k] = v
		}
	}
	for k, v := range m {
		size += len(k) + len(v)
	}
	if size > maxMeta {
		return "", nil, &s3Error{http.StatusBadRequest, "MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size of 2 KB"}
	}
	return typ, m, nil
}

// toAttrs sorts what requestMeta found into real attributes and the rest.
func toAttrs(typ string, m map[string]string) (a meta.Attrs, err error) {
	a.Type, a.Meta = &typ, map[string]string{}
	for k, v := range m {
		var ok bool
		switch k {
		case "uid":
			a.UID, ok = parseID(v)
		case "gid":
			a.GID, ok = parseID(v)
		case "mode":
			a.Mode, ok = parseMode(v)
		case "mtime":
			a.Mtime, ok = parseTime(v)
		default:
			a.Meta[k], ok = v, true
		}
		if !ok {
			return a, invalid(fmt.Sprintf("%s%s: %q isn't valid", metaPrefix, k, v))
		}
	}
	return a, nil
}

func requestAttrs(h http.Header) (meta.Attrs, error) {
	typ, m, err := requestMeta(h)
	if err != nil {
		return meta.Attrs{}, err
	}
	return toAttrs(typ, m)
}

func parseID(v string) (*uint32, bool) {
	n, err := strconv.ParseUint(v, 10, 32)
	id := uint32(n)
	return &id, err == nil
}

// parseMode reads a mode in octal, with or without the bits for the kind of
// file, or in decimal with them, as some versions of s3fs write it. No number
// is valid as both.
func parseMode(v string) (*uint32, bool) {
	const kinds, regular, folder = 0170000, 0100000, 0040000
	v = strings.TrimPrefix(v, "0o")
	n, err := strconv.ParseUint(v, 8, 32)
	if err != nil || n > 0177777 || n&kinds != 0 && n&kinds != regular && n&kinds != folder {
		n, err = strconv.ParseUint(v, 10, 32)
		if err != nil || n > 0177777 || n&kinds != regular && n&kinds != folder {
			return nil, false
		}
	}
	mode := uint32(n & 07777)
	return &mode, true
}

// parseTime reads Unix seconds with an optional fraction, or RFC 3339.
func parseTime(v string) (*int64, bool) {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		num, negative := strings.CutPrefix(v, "-")
		whole, frac, _ := strings.Cut(num, ".")
		if strings.Trim(frac, "0123456789") != "" {
			return nil, false
		}
		sec, err := strconv.ParseUint(whole, 10, 40)
		if err != nil {
			return nil, false
		}
		nano, _ := strconv.Atoi((frac + "000000000")[:9])
		t = time.Unix(int64(sec), int64(nano))
		if negative {
			t = time.Unix(-int64(sec), -int64(nano))
		}
	}
	if t.Before(time.Unix(0, math.MinInt64)) || t.After(time.Unix(0, math.MaxInt64)) {
		return nil, false
	}
	ns := t.UnixNano()
	return &ns, true
}

func formatTime(ns int64) string {
	sign := ""
	u := uint64(ns)
	if ns < 0 {
		sign, u = "-", -u
	}
	s := fmt.Sprintf("%s%d.%09d", sign, u/1e9, u%1e9)
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

// objectHeaders describes an object in an answer.
func objectHeaders(h http.Header, i *meta.Inode) {
	for k, v := range i.Meta {
		if name, ok := strings.CutPrefix(k, ":"); ok {
			h.Set(name, v)
		} else {
			own(h, k, v)
		}
	}
	typ, kind := i.Type, 0100000
	if i.Kind == meta.Dir {
		kind = 0040000
	}
	if typ == "" {
		if typ = defaultType; i.Kind == meta.Dir {
			typ = "application/x-directory"
		}
	}
	h.Set("Content-Type", typ)
	h.Set("Etag", quote(i.Tag()))
	h.Set("Last-Modified", httpTime(i.Mtime))
	h.Set("Accept-Ranges", "bytes")
	lockHeaders(h, i.Lock)
	if len(i.Tags) > 0 {
		h.Set("X-Amz-Tagging-Count", strconv.Itoa(len(i.Tags)))
	}
	own(h, "uid", strconv.FormatUint(uint64(i.UID), 10))
	own(h, "gid", strconv.FormatUint(uint64(i.GID), 10))
	// The leading 0 makes it octal for everybody who reads it.
	own(h, "mode", fmt.Sprintf("0%o", uint32(kind)|i.Mode&07777))
	own(h, "mtime", formatTime(i.Mtime))
}

// own sets a user's own metadata. It goes out in lower case, which h.Set would
// change: some SDKs give programs the names as they arrive.
func own(h http.Header, name, v string) { h[metaPrefix+name] = []string{v} }

func httpTime(ns int64) string { return time.Unix(0, ns).UTC().Format(http.TimeFormat) }

// checkKey refuses a key that can't be a path before anything is uploaded for it.
func checkKey(key string) error {
	if len(key) > 1024 {
		return &s3Error{http.StatusBadRequest, "KeyTooLongError", "Your key is too long: at most 1024 bytes"}
	}
	if !utf8.ValidString(key) {
		return invalid("The key isn't valid UTF-8")
	}
	if _, _, err := meta.SplitPath(key); err != nil {
		return invalid("The key can't be stored as a path. No part between slashes may be empty, \".\", \"..\", or over 255 bytes, or have a zero byte in it")
	}
	return nil
}
