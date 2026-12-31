// Derived from Knot Pro (internal/filestore/s3), copyright Paul Arlott.

package s3

import (
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
)

type listEntry struct {
	Key          string
	LastModified string
	ETag         string
	Size         uint64
	StorageClass string
	Owner        *owner `xml:",omitempty"`
}

type commonPrefix struct{ Prefix string }

// number reads a parameter that limits a listing.
func number(q url.Values, name string, most int) (int, error) {
	v := q.Get(name)
	if v == "" {
		return most, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, invalid(name + " must be a non-negative integer")
	}
	return min(n, most), nil
}

// encoder returns what writes keys as the client asked for them.
func encoder(q url.Values) (enc func(string) string, name string, err error) {
	switch name = q.Get("encoding-type"); name {
	case "":
		return func(s string) string { return s }, "", nil
	case "url":
		return func(s string) string { return uriEncode(s, false) }, name, nil
	}
	return nil, "", invalid("Invalid Encoding Method specified in Request")
}

// list answers ListObjects, versions 1 and 2.
func (rq *request) list() error {
	q := rq.q
	v2 := q.Get("list-type") == "2"
	if q.Has("list-type") && !v2 {
		return invalid("list-type must be 2")
	}
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	if delimiter != "" && delimiter != "/" {
		return notImplemented("a delimiter other than /")
	}
	most, err := number(q, "max-keys", 1000)
	if err != nil {
		return err
	}
	enc, encoding, err := encoder(q)
	if err != nil {
		return err
	}
	after := q.Get("marker")
	if v2 {
		after = q.Get("start-after")
		if t := q.Get("continuation-token"); t != "" {
			b, err := base64.RawURLEncoding.DecodeString(t)
			if err != nil {
				return invalid("The continuation token provided is incorrect")
			}
			after = string(b)
		}
	}
	l, err := rq.s.c.List(rq.ctx, &meta.QList{Bucket: rq.bucket, Prefix: prefix, Delimiter: delimiter, After: after, Max: most, By: rq.user.Who()})
	if err != nil {
		return err
	}
	var contents []listEntry
	for _, o := range l.Objects {
		if !strings.HasPrefix(o.Path, prefix) {
			continue // the masters also give files the prefix begins with
		}
		e := listEntry{Key: enc(o.Path), LastModified: s3Time(o.Mtime), ETag: quote(o.Tag), Size: o.Size, StorageClass: "STANDARD"}
		if !v2 || q.Get("fetch-owner") == "true" {
			e.Owner = rq.owner()
		}
		contents = append(contents, e)
	}
	var prefixes []commonPrefix
	for _, p := range l.Prefixes {
		prefixes = append(prefixes, commonPrefix{enc(p)})
	}
	if v2 {
		next := ""
		if l.Next != "" {
			next = base64.RawURLEncoding.EncodeToString([]byte(l.Next))
		}
		return rq.xml(http.StatusOK, struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			Xmlns                 string   `xml:"xmlns,attr"`
			Name                  string
			Prefix                string
			Delimiter             string `xml:",omitempty"`
			MaxKeys               int
			EncodingType          string `xml:",omitempty"`
			KeyCount              int
			IsTruncated           bool
			ContinuationToken     string `xml:",omitempty"`
			NextContinuationToken string `xml:",omitempty"`
			StartAfter            string `xml:",omitempty"`
			Contents              []listEntry
			CommonPrefixes        []commonPrefix
		}{Xmlns: xmlns, Name: rq.bucket, Prefix: enc(prefix), Delimiter: delimiter, MaxKeys: most, EncodingType: encoding,
			KeyCount: len(contents) + len(prefixes), IsTruncated: next != "", ContinuationToken: q.Get("continuation-token"),
			NextContinuationToken: next, StartAfter: enc(q.Get("start-after")), Contents: contents, CommonPrefixes: prefixes})
	}
	return rq.xml(http.StatusOK, struct {
		XMLName        xml.Name `xml:"ListBucketResult"`
		Xmlns          string   `xml:"xmlns,attr"`
		Name           string
		Prefix         string
		Marker         string
		NextMarker     string `xml:",omitempty"`
		Delimiter      string `xml:",omitempty"`
		MaxKeys        int
		EncodingType   string `xml:",omitempty"`
		IsTruncated    bool
		Contents       []listEntry
		CommonPrefixes []commonPrefix
	}{Xmlns: xmlns, Name: rq.bucket, Prefix: enc(prefix), Marker: enc(after), NextMarker: enc(l.Next), Delimiter: delimiter,
		MaxKeys: most, EncodingType: encoding, IsTruncated: l.Next != "", Contents: contents, CommonPrefixes: prefixes})
}
