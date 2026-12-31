package s3

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

var errNoLifecycle = &s3Error{http.StatusNotFound, "NoSuchLifecycleConfiguration", "The lifecycle configuration does not exist"}

func badRule(text string) error { return &s3Error{http.StatusBadRequest, "InvalidRequest", text} }

// count reads a number from 1 on, 0 if it isn't there.
func (e *element) count(name string) (uint32, error) {
	x, err := e.one(name)
	if err != nil || x == nil {
		return 0, err
	}
	v, err := e.value(name)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(v, 10, 31)
	if err != nil || n == 0 {
		return 0, invalid("'" + name + "' has to be a positive number")
	}
	return uint32(n), nil
}

func readLifecycle(e *element) ([]meta.LifeRule, error) {
	if err := e.only("Rule"); err != nil {
		return nil, err
	}
	if len(e.in) == 0 {
		return nil, errMalformedXML
	}
	if len(e.in) > meta.MaxLifeRules {
		return nil, badRule(fmt.Sprintf("A bucket can have %d rules", meta.MaxLifeRules))
	}
	var rules []meta.LifeRule
	ids := map[string]bool{}
	for _, x := range e.in {
		r, err := readRule(x)
		if err != nil {
			return nil, err
		}
		if r.ID != "" && ids[r.ID] {
			return nil, invalid("Rule ID must be unique. Found same ID for more than one rule")
		}
		ids[r.ID] = true
		rules = append(rules, r)
	}
	for n := range rules { // as S3 names those that have none
		for k := n + 1; rules[n].ID == ""; k++ {
			if id := fmt.Sprint("rule-", k); !ids[id] {
				rules[n].ID, ids[id] = id, true
			}
		}
		if err := rules[n].Valid(); err != nil {
			return nil, badRule(err.Text)
		}
	}
	return rules, nil
}

func readRule(e *element) (r meta.LifeRule, err error) {
	for _, x := range e.in {
		if x.name == "Transition" || x.name == "NoncurrentVersionTransition" {
			return r, notImplemented(x.name + ". There are no storage classes: what isn't written for a while goes to other disks by the bucket's archive setting, sennit bucket set BUCKET --archive-copies")
		}
	}
	if err := e.only("ID", "Status", "Prefix", "Filter", "Expiration", "NoncurrentVersionExpiration", "AbortIncompleteMultipartUpload"); err != nil {
		return r, err
	}
	if r.ID, err = e.value("ID"); err != nil {
		return r, err
	}
	switch v, err := e.value("Status"); {
	case err != nil:
		return r, err
	case v == "Disabled":
		r.Off = true
	case v != "Enabled":
		return r, errMalformedXML
	}
	filter, err := e.one("Filter")
	if err != nil {
		return r, err
	}
	prefix, err := e.one("Prefix")
	if err != nil {
		return r, err
	}
	switch {
	case (filter == nil) == (prefix == nil): // one has to be there, though it may be empty
		return r, errMalformedXML
	case prefix != nil:
		if len(prefix.in) > 0 {
			return r, errMalformedXML
		}
		r.Prefix = prefix.text
	default:
		if err := readFilter(filter, &r); err != nil {
			return r, err
		}
	}
	if x, err := e.one("Expiration"); err != nil {
		return r, err
	} else if x != nil {
		if err := readExpiration(x, &r); err != nil {
			return r, err
		}
	}
	if x, err := e.one("NoncurrentVersionExpiration"); err != nil {
		return r, err
	} else if x != nil {
		if err := x.only("NoncurrentDays", "NewerNoncurrentVersions"); err != nil {
			return r, err
		}
		if r.OldDays, err = x.count("NoncurrentDays"); err != nil {
			return r, err
		}
		if r.OldKeep, err = x.count("NewerNoncurrentVersions"); err != nil {
			return r, err
		}
		if r.OldDays == 0 {
			return r, errMalformedXML
		}
	}
	if x, err := e.one("AbortIncompleteMultipartUpload"); err != nil {
		return r, err
	} else if x != nil {
		if err := x.only("DaysAfterInitiation"); err != nil {
			return r, err
		}
		if r.Uploads, err = x.count("DaysAfterInitiation"); err != nil {
			return r, err
		}
		if r.Uploads == 0 {
			return r, errMalformedXML
		}
	}
	return r, nil
}

func readFilter(e *element, r *meta.LifeRule) error {
	if and, err := e.one("And"); err != nil {
		return err
	} else if and != nil {
		if len(e.in) > 1 || len(and.in) < 2 {
			return errMalformedXML
		}
		e = and
	} else if len(e.in) > 1 {
		return errMalformedXML
	}
	if err := e.only("Prefix", "Tag", "ObjectSizeGreaterThan", "ObjectSizeLessThan"); err != nil {
		return err
	}
	if p, err := e.one("Prefix"); err != nil {
		return err
	} else if p != nil {
		if len(p.in) > 0 {
			return errMalformedXML
		}
		r.Prefix = p.text
	}
	for _, x := range e.in {
		if x.name != "Tag" {
			continue
		}
		k, v, err := readTag(x)
		if err != nil {
			return err
		}
		if _, twice := r.Tags[k]; twice {
			return badRule("Duplicate Tag Keys are not allowed.")
		}
		if r.Tags == nil {
			r.Tags = map[string]string{}
		}
		r.Tags[k] = v
	}
	size := func(name string) (n uint64, there bool, err error) {
		x, err := e.one(name)
		if err != nil || x == nil {
			return 0, false, err
		}
		v, err := e.value(name)
		if err != nil {
			return 0, false, err
		}
		if n, err = strconv.ParseUint(v, 10, 62); err != nil {
			return 0, false, invalid("'" + name + "' has to be a number of bytes")
		}
		return n, true, nil
	}
	if n, there, err := size("ObjectSizeGreaterThan"); err != nil {
		return err
	} else if there {
		r.Min = n + 1
	}
	if n, there, err := size("ObjectSizeLessThan"); err != nil {
		return err
	} else if there {
		if n == 0 {
			return invalid("'ObjectSizeLessThan' has to be a positive number")
		}
		r.Max = n
	}
	return nil
}

func readExpiration(e *element, r *meta.LifeRule) (err error) {
	if err := e.only("Days", "Date", "ExpiredObjectDeleteMarker"); err != nil {
		return err
	}
	if len(e.in) != 1 {
		return errMalformedXML
	}
	if r.Days, err = e.count("Days"); err != nil {
		return err
	}
	if v, err := e.value("Date"); err != nil {
		return err
	} else if e.in[0].name == "Date" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			if t, err = time.Parse(time.DateOnly, v); err != nil {
				return invalid("'Date' must be in ISO 8601 format")
			}
		}
		if t = t.UTC(); !t.Equal(t.Truncate(24*time.Hour)) || t.Year() < 1971 || t.Year() > 2200 {
			return invalid("'Date' must be at midnight GMT")
		}
		r.Date = t.UnixNano()
	}
	switch v, err := e.value("ExpiredObjectDeleteMarker"); {
	case err != nil:
		return err
	case v == "true":
		r.Markers = true
	case e.in[0].name != "ExpiredObjectDeleteMarker":
	case v != "false":
		return errMalformedXML
	}
	return nil
}

type (
	ruleXML struct {
		ID         string
		Status     string
		Filter     filterXML
		Expiration *expirationXML                        `xml:",omitempty"`
		Old        *oldXML                               `xml:"NoncurrentVersionExpiration"`
		Uploads    *struct{ DaysAfterInitiation uint32 } `xml:"AbortIncompleteMultipartUpload"`
	}
	filterXML struct {
		conditionsXML
		And *conditionsXML
	}
	conditionsXML struct {
		Prefix  *string `xml:",omitempty"`
		Tag     []tag
		Greater *uint64 `xml:"ObjectSizeGreaterThan"`
		Less    uint64  `xml:"ObjectSizeLessThan,omitempty"`
	}
	expirationXML struct {
		Days    uint32 `xml:",omitempty"`
		Date    string `xml:",omitempty"`
		Markers bool   `xml:"ExpiredObjectDeleteMarker,omitempty"`
	}
	oldXML struct {
		NoncurrentDays          uint32
		NewerNoncurrentVersions uint32 `xml:",omitempty"`
	}
)

func writeRule(r meta.LifeRule) ruleXML {
	x := ruleXML{ID: r.ID, Status: "Enabled"}
	if r.Off {
		x.Status = "Disabled"
	}
	c := conditionsXML{Tag: tagList(r.Tags), Less: r.Max}
	n := len(c.Tag)
	if r.Min > 0 {
		g := r.Min - 1
		c.Greater = &g
		n++
	}
	if r.Max > 0 {
		n++
	}
	if r.Prefix != "" || n == 0 {
		c.Prefix = &r.Prefix
		n++
	}
	if n > 1 {
		x.Filter.And = &c
	} else {
		x.Filter.conditionsXML = c
	}
	if r.Days > 0 || r.Date != 0 || r.Markers {
		x.Expiration = &expirationXML{Days: r.Days, Markers: r.Markers}
		if r.Date != 0 {
			x.Expiration.Date = s3Time(r.Date)
		}
	}
	if r.OldDays > 0 {
		x.Old = &oldXML{r.OldDays, r.OldKeep}
	}
	if r.Uploads > 0 {
		x.Uploads = &struct{ DaysAfterInitiation uint32 }{r.Uploads}
	}
	return x
}

func (rq *request) lifecycle() error {
	l, err := rq.s.c.Lifecycle(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	if len(l.Rules) == 0 {
		return errNoLifecycle
	}
	var rules []ruleXML
	for _, r := range l.Rules {
		rules = append(rules, writeRule(r))
	}
	return rq.xml(http.StatusOK, struct {
		XMLName xml.Name  `xml:"LifecycleConfiguration"`
		Xmlns   string    `xml:"xmlns,attr"`
		Rules   []ruleXML `xml:"Rule"`
	}{Xmlns: xmlns, Rules: rules})
}

func (rq *request) setLifecycle() error {
	e, err := rq.readTree("LifecycleConfiguration")
	if err != nil {
		return err
	}
	rules, err := readLifecycle(e)
	if err != nil {
		return err
	}
	if _, err := rq.s.c.SetLifecycle(rq.ctx, rq.bucket, rules); err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

func (rq *request) deleteLifecycle() error {
	if _, err := rq.s.c.SetLifecycle(rq.ctx, rq.bucket, nil); err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}
