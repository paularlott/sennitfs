package s3

import (
	"encoding/xml"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

const (
	hLockMode  = "X-Amz-Object-Lock-Mode"
	hLockUntil = "X-Amz-Object-Lock-Retain-Until-Date"
	hLockHold  = "X-Amz-Object-Lock-Legal-Hold"
)

var (
	errNoLock       = &s3Error{http.StatusNotFound, "NoSuchObjectLockConfiguration", "The specified object does not have a ObjectLock configuration"}
	errNoLockBucket = &s3Error{http.StatusNotFound, "ObjectLockConfigurationNotFoundError", "Object Lock configuration does not exist for this bucket"}
	errLockBucket   = &s3Error{http.StatusBadRequest, "InvalidRequest", "Bucket is missing Object Lock Configuration"}
	errLockPast     = &s3Error{http.StatusBadRequest, "InvalidArgument", "The retain until date must be in the future"}
)

var lockModes = map[uint8]string{meta.Governance: "GOVERNANCE", meta.Compliance: "COMPLIANCE"}

func lockMode(v string) (uint8, error) {
	for m, name := range lockModes {
		if v == name {
			return m, nil
		}
	}
	return 0, invalid("Unknown object lock mode: it is GOVERNANCE or COMPLIANCE")
}

func lockTime(v string) (int64, error) {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil || t.After(time.Unix(0, math.MaxInt64)) || t.Before(time.Unix(0, 0)) {
		return 0, invalid("The retain until date must be in ISO 8601 format")
	}
	return t.UnixNano(), nil
}

// requestLock reads the lock a new object is to have, nil for none.
func (rq *request) requestLock() (*meta.ObjectLock, error) {
	h := rq.r.Header
	mode, until, hold := h.Get(hLockMode), h.Get(hLockUntil), h.Get(hLockHold)
	if mode == "" && until == "" && hold == "" {
		return nil, nil
	}
	l := &meta.ObjectLock{}
	if (mode == "") != (until == "") {
		return nil, invalid("x-amz-object-lock-retain-until-date and x-amz-object-lock-mode must both be supplied")
	}
	if mode != "" {
		var err error
		if l.Mode, err = lockMode(mode); err != nil {
			return nil, err
		}
		if l.Until, err = lockTime(until); err != nil {
			return nil, err
		}
		if l.Until <= rq.s.now().UnixNano() { // the masters look at it again
			return nil, errLockPast
		}
	}
	switch hold {
	case "ON":
		l.Hold = true
	case "", "OFF":
	default:
		return nil, invalid("x-amz-object-lock-legal-hold must be ON or OFF")
	}
	if strings.HasSuffix(rq.object, "/") {
		return nil, notImplemented("locking a folder")
	}
	return l, nil
}

func lockHeaders(h http.Header, l *meta.ObjectLock) {
	if l == nil {
		return
	}
	if l.Mode != 0 {
		h.Set(hLockMode, lockModes[l.Mode])
		h.Set(hLockUntil, s3Time(l.Until))
	}
	if l.Hold {
		h.Set(hLockHold, "ON")
	}
}

// lockable finds the object of a request about locks.
func (rq *request) lockable() (*meta.Inode, error) {
	version, err := rq.version()
	if err != nil {
		return nil, err
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return nil, err
	}
	if b.Lock == nil {
		return nil, errLockBucket
	}
	return rq.lookup(rq.bucket, rq.object, version, 0)
}

type retention struct {
	XMLName         xml.Name `xml:"Retention"`
	Xmlns           string   `xml:"xmlns,attr"`
	Mode            string
	RetainUntilDate string
}

func (rq *request) retention() error {
	i, err := rq.lockable()
	if err != nil {
		return err
	}
	if i.Lock == nil || i.Lock.Mode == 0 {
		return errNoLock
	}
	rq.versionHeader(i)
	return rq.xml(http.StatusOK, retention{Xmlns: xmlns, Mode: lockModes[i.Lock.Mode], RetainUntilDate: s3Time(i.Lock.Until)})
}

func readRetention(e *element) (*meta.Retention, error) {
	r := &meta.Retention{}
	if err := e.only("Mode", "RetainUntilDate"); err != nil {
		return nil, err
	}
	mode, err := e.value("Mode")
	if err != nil {
		return nil, err
	}
	until, err := e.value("RetainUntilDate")
	if err != nil {
		return nil, err
	}
	if mode == "" && until == "" {
		return r, nil // which ends it
	}
	if mode == "" || until == "" {
		return nil, errMalformedXML
	}
	if r.Mode, err = lockMode(mode); err != nil {
		return nil, errMalformedXML
	}
	r.Until, err = lockTime(until)
	return r, err
}

func (rq *request) setRetention() error {
	e, err := rq.readTree("Retention")
	if err != nil {
		return err
	}
	r, err := readRetention(e)
	if err != nil {
		return err
	}
	if r.Mode != 0 && r.Until <= rq.s.now().UnixNano() {
		return errLockPast
	}
	bypass, err := rq.bypass()
	if err != nil {
		return err
	}
	if r.Mode == meta.Compliance && !bypass {
		// To the masters that is stronger, and so always fine. But nobody can take
		// it back, so S3 asks for the same right as to end the lock.
		i, err := rq.lockable()
		if err != nil {
			return err
		}
		if l := i.Lock; l != nil && l.Mode == meta.Governance && l.Until > rq.s.now().UnixNano() {
			return errAccessDenied
		}
	}
	return rq.markLock(&meta.MarkObject{Retain: r, Bypass: bypass})
}

func (rq *request) legalHold() error {
	i, err := rq.lockable()
	if err != nil {
		return err
	}
	rq.versionHeader(i)
	return rq.xml(http.StatusOK, struct {
		XMLName xml.Name `xml:"LegalHold"`
		Xmlns   string   `xml:"xmlns,attr"`
		Status  string
	}{Xmlns: xmlns, Status: map[bool]string{true: "ON", false: "OFF"}[i.Lock != nil && i.Lock.Hold]})
}

func (rq *request) setLegalHold() error {
	e, err := rq.readTree("LegalHold")
	if err != nil {
		return err
	}
	if err := e.only("Status"); err != nil {
		return err
	}
	v, err := e.value("Status")
	if err != nil || v != "ON" && v != "OFF" {
		return errMalformedXML
	}
	on := v == "ON"
	return rq.markLock(&meta.MarkObject{Hold: &on})
}

func (rq *request) markLock(m *meta.MarkObject) error {
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	if b.Lock == nil {
		return errLockBucket
	}
	if err := rq.mark(m); err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

// mark changes what the object of the request has besides its content.
func (rq *request) mark(m *meta.MarkObject) (err error) {
	m.Bucket, m.Path, m.By = rq.bucket, rq.object, rq.user.Who()
	if m.Version, err = rq.version(); err != nil {
		return err
	}
	g, err := rq.s.c.MarkObject(rq.ctx, m)
	if meta.CodeOf(err) == meta.NoEntry && m.Version != "" {
		// Not there, or a delete marker.
		if _, err := rq.lookup(rq.bucket, rq.object, m.Version, 0); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	if g.Version != meta.NullVersion || m.Version != "" {
		rq.w.Header().Set(hVersion, g.Version)
	}
	return nil
}

func (rq *request) bucketLock() error {
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	if b.Lock == nil {
		return errNoLockBucket
	}
	type rule struct {
		Mode  string `xml:"DefaultRetention>Mode"`
		Days  uint32 `xml:"DefaultRetention>Days,omitempty"`
		Years uint32 `xml:"DefaultRetention>Years,omitempty"`
	}
	out := struct {
		XMLName           xml.Name `xml:"ObjectLockConfiguration"`
		Xmlns             string   `xml:"xmlns,attr"`
		ObjectLockEnabled string
		Rule              *rule
	}{Xmlns: xmlns, ObjectLockEnabled: "Enabled"}
	if l := b.Lock; l.Mode != 0 {
		out.Rule = &rule{lockModes[l.Mode], l.Days, l.Years}
	}
	return rq.xml(http.StatusOK, out)
}

func readLockRule(e *element) (*meta.LockRule, error) {
	l := &meta.LockRule{}
	if err := e.only("ObjectLockEnabled", "Rule"); err != nil {
		return nil, err
	}
	if v, err := e.value("ObjectLockEnabled"); err != nil || v != "Enabled" {
		return nil, errMalformedXML
	}
	rule, err := e.one("Rule")
	if err != nil || rule == nil {
		return l, err
	}
	if err := rule.only("DefaultRetention"); err != nil {
		return nil, err
	}
	d, err := rule.one("DefaultRetention")
	if err != nil || d == nil {
		return nil, errMalformedXML
	}
	if err := d.only("Mode", "Days", "Years"); err != nil {
		return nil, err
	}
	mode, err := d.value("Mode")
	if err != nil {
		return nil, err
	}
	if l.Mode, err = lockMode(mode); err != nil {
		return nil, errMalformedXML
	}
	set := 0
	for _, x := range []struct {
		name string
		to   *uint32
		most uint64
	}{{"Days", &l.Days, meta.MaxLockDays}, {"Years", &l.Years, meta.MaxLockYears}} {
		v, err := d.value(x.name)
		if err != nil {
			return nil, err
		}
		if v == "" {
			continue
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n == 0 || n > x.most {
			return nil, invalid("Default retention must be a positive number, of days up to 36500 or of years up to 100")
		}
		*x.to = uint32(n)
		set++
	}
	if set != 1 {
		return nil, errMalformedXML
	}
	return l, nil
}

func (rq *request) setBucketLock() error {
	e, err := rq.readTree("ObjectLockConfiguration")
	if err != nil {
		return err
	}
	l, err := readLockRule(e)
	if err != nil {
		return err
	}
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	if b.Versioning != meta.Versioned {
		return &s3Error{http.StatusConflict, "InvalidBucketState", "Versioning must be 'Enabled' on the bucket to apply a Object Lock configuration"}
	}
	if _, err := rq.s.c.SetObjects(rq.ctx, &meta.SetObjects{Bucket: rq.bucket, Lock: l}); err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}
