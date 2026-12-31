package s3

import (
	"encoding/xml"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
)

const hTags = "X-Amz-Tagging"

func badTag(text string) error { return &s3Error{http.StatusBadRequest, "InvalidTag", text} }

func checkTags(m map[string]string) error {
	if len(m) > meta.MaxTags {
		return &s3Error{http.StatusBadRequest, "BadRequest", "Object tags cannot be greater than 10"}
	}
	if e := meta.ValidTags(m); e != nil {
		return badTag(e.Text)
	}
	return nil
}

// headerTags reads x-amz-tagging, which is written like a query.
func headerTags(v string) (map[string]string, error) {
	if v == "" {
		return nil, nil
	}
	q, err := url.ParseQuery(v)
	if err != nil {
		return nil, invalid("The header 'x-amz-tagging' shall be encoded as UTF-8 then URLEncoded URL query parameters without tag name duplicates")
	}
	m := map[string]string{}
	for k, l := range q {
		if len(l) > 1 {
			return nil, invalid("The header 'x-amz-tagging' has the tag " + strconv.Quote(k) + " more than once")
		}
		m[k] = l[0]
	}
	return m, checkTags(m)
}

func readTags(e *element) (map[string]string, error) {
	if err := e.only("TagSet"); err != nil {
		return nil, err
	}
	set, err := e.one("TagSet")
	if err != nil || set == nil {
		return nil, errMalformedXML
	}
	m := map[string]string{}
	for _, t := range set.in {
		if t.name != "Tag" {
			return nil, errMalformedXML
		}
		k, v, err := readTag(t)
		if err != nil {
			return nil, err
		}
		if _, twice := m[k]; twice {
			return nil, badTag("Cannot provide multiple Tags with the same key")
		}
		m[k] = v
	}
	return m, checkTags(m)
}

func readTag(e *element) (k, v string, err error) {
	if err := e.only("Key", "Value"); err != nil {
		return "", "", err
	}
	key, err := e.one("Key")
	if err != nil || key == nil || len(key.in) > 0 {
		return "", "", errMalformedXML
	}
	value, err := e.one("Value")
	if err != nil || value == nil || len(value.in) > 0 {
		return "", "", errMalformedXML
	}
	return key.text, value.text, nil // spaces count
}

type tag struct{ Key, Value string }

func tagList(m map[string]string) (l []tag) {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		l = append(l, tag{k, m[k]})
	}
	return l
}

func (rq *request) tagging() error {
	version, err := rq.version()
	if err != nil {
		return err
	}
	i, err := rq.lookup(rq.bucket, rq.object, version, 0)
	if err != nil {
		return err
	}
	rq.versionHeader(i)
	return rq.xml(http.StatusOK, struct {
		XMLName xml.Name `xml:"Tagging"`
		Xmlns   string   `xml:"xmlns,attr"`
		Tags    struct {
			Tag []tag
		} `xml:"TagSet"`
	}{Xmlns: xmlns, Tags: struct{ Tag []tag }{tagList(i.Tags)}})
}

func (rq *request) setTagging() error {
	e, err := rq.readTree("Tagging")
	if err != nil {
		return err
	}
	m, err := readTags(e)
	if err != nil {
		return err
	}
	if err := rq.mark(&meta.MarkObject{SetTags: true, Tags: m}); err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

func (rq *request) deleteTagging() error {
	if err := rq.mark(&meta.MarkObject{SetTags: true}); err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

// tagsDirective says whether a copy gets the tags of the request, and not those of
// what it is made of.
func tagsDirective(h http.Header) (replace bool, err error) {
	switch v := h.Get("X-Amz-Tagging-Directive"); strings.ToUpper(v) {
	case "", "COPY":
		return false, nil
	case "REPLACE":
		return true, nil
	}
	return false, invalid("Unknown tagging directive")
}
