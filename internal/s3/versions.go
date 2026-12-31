package s3

import (
	"encoding/xml"
	"net/http"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

const (
	hVersion = "X-Amz-Version-Id"
	hMarker  = "X-Amz-Delete-Marker"
	hBypass  = "X-Amz-Bypass-Governance-Retention"
)

var (
	errNoSuchVersion = &s3Error{http.StatusNotFound, "NoSuchVersion", "The specified version does not exist"}
	errVersionID     = &s3Error{http.StatusBadRequest, "InvalidArgument", "Invalid version id specified"}
)

// version is the one a request names, "" for none.
func (rq *request) version() (string, error) {
	v := rq.q.Get("versionId")
	if rq.q.Has("versionId") && !meta.ValidVersion(v) {
		return "", errVersionID
	}
	return v, nil
}

// versionHeader says in the answer which version it is about, if it has an id.
func (rq *request) versionHeader(i *meta.Inode) {
	if i.Ver != 0 || rq.q.Has("versionId") {
		rq.w.Header().Set(hVersion, i.VersionID())
	}
}

// lookup finds an object, or a version of it, that the user may do something with.
func (rq *request) lookup(bucket, key, version string, need uint32) (*meta.Inode, error) {
	if version == "" {
		return rq.path(bucket, key, need)
	}
	f, err := rq.s.c.Version(rq.ctx, &meta.QVersion{Bucket: bucket, Path: key, ID: version, By: rq.user.Who(), Need: need})
	if meta.CodeOf(err) == meta.NoEntry {
		return nil, errNoSuchVersion
	}
	if err != nil {
		return nil, err
	}
	if f.Inode == nil {
		return nil, &markerError{f.ID, f.At}
	}
	return f.Inode, nil
}

// markerError is for a request about a version that is a delete marker.
type markerError struct {
	id string
	at int64
}

func (e *markerError) Error() string { return "it is a delete marker" }

// aboutMarker adds what S3 says of a delete marker to the answer to a request that
// failed for one.
func (rq *request) aboutMarker(err error) error {
	h := rq.w.Header()
	if m, ok := err.(*markerError); ok {
		h.Set(hMarker, "true")
		h.Set(hVersion, m.id)
		h.Set("Last-Modified", time.Unix(0, m.at).UTC().Format(http.TimeFormat))
		return errMethodAllowed
	}
	if e, ok := err.(*meta.Error); ok && e.Code == meta.NoEntry && e.Marker != "" {
		h.Set(hMarker, "true")
		h.Set(hVersion, e.Marker)
	}
	return err
}

// bypass says whether the user asks to end locks in governance mode, which only one
// who may do everything can.
func (rq *request) bypass() (bool, error) {
	switch v := rq.r.Header.Get(hBypass); {
	case v == "" || strings.EqualFold(v, "false"):
		return false, nil
	case !strings.EqualFold(v, "true"):
		return false, invalid("x-amz-bypass-governance-retention must be true or false")
	case !rq.user.Admin:
		return false, errAccessDenied
	}
	return true, nil
}

func (rq *request) versioning() error {
	b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	return rq.xml(http.StatusOK, struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		Xmlns   string   `xml:"xmlns,attr"`
		Status  string   `xml:",omitempty"`
	}{Xmlns: xmlns, Status: map[uint8]string{meta.Versioned: "Enabled", meta.Suspended: "Suspended"}[b.Versioning]})
}

func readVersioning(e *element) (uint8, error) {
	if err := e.only("Status", "MfaDelete"); err != nil {
		return 0, err
	}
	if v, err := e.value("MfaDelete"); err != nil {
		return 0, err
	} else if v != "" && v != "Disabled" {
		return 0, notImplemented("MfaDelete")
	}
	v, err := e.value("Status")
	switch {
	case err != nil:
		return 0, err
	case v == "Enabled":
		return meta.Versioned, nil
	case v == "Suspended":
		return meta.Suspended, nil
	}
	return 0, errMalformedXML
}

func (rq *request) setVersioning() error {
	e, err := rq.readTree("VersioningConfiguration")
	if err != nil {
		return err
	}
	v, err := readVersioning(e)
	if err != nil {
		return err
	}
	if v == meta.Suspended {
		b, err := rq.s.c.Bucket(rq.ctx, rq.bucket)
		if err != nil {
			return err
		}
		if b.Versioning == meta.Unversioned {
			return invalid("The bucket keeps no versions, so there is nothing to suspend")
		}
	}
	_, err = rq.s.c.SetObjects(rq.ctx, &meta.SetObjects{Bucket: rq.bucket, Versioning: &v})
	if meta.CodeOf(err) == meta.Retained {
		return &s3Error{http.StatusConflict, "InvalidBucketState", "Objects in this bucket can be locked, so its versioning can't be suspended"}
	}
	if err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusOK)
	return nil
}

// listVersions answers ListObjectVersions.
func (rq *request) listVersions() error {
	q := rq.q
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
	key, id := q.Get("key-marker"), q.Get("version-id-marker")
	switch {
	case id != "" && key == "":
		return invalid("A version-id marker cannot be specified without a key marker")
	case id != "" && !meta.ValidVersion(id):
		return errVersionID
	}
	l, err := rq.s.c.Versions(rq.ctx, &meta.QVersions{Bucket: rq.bucket, Prefix: prefix, Delimiter: delimiter, AfterPath: key, AfterID: id, Max: most, By: rq.user.Who()})
	if err != nil {
		return err
	}
	type version struct {
		XMLName      xml.Name
		Key          string
		VersionId    string
		IsLatest     bool
		LastModified string
		ETag         string  `xml:",omitempty"`
		Size         *uint64 `xml:",omitempty"`
		StorageClass string  `xml:",omitempty"`
		Owner        *owner
	}
	var versions []version
	for _, v := range l.Versions {
		x := version{XMLName: xml.Name{Local: "DeleteMarker"}, Key: enc(v.Path), VersionId: v.ID, IsLatest: v.Latest, LastModified: s3Time(v.Mtime), Owner: rq.owner()}
		if !v.Marker {
			x.XMLName.Local, x.ETag, x.Size, x.StorageClass = "Version", quote(v.Tag), &v.Size, "STANDARD"
		}
		versions = append(versions, x)
	}
	var prefixes []commonPrefix
	for _, p := range l.Prefixes {
		prefixes = append(prefixes, commonPrefix{enc(p)})
	}
	return rq.xml(http.StatusOK, struct {
		XMLName             xml.Name `xml:"ListVersionsResult"`
		Xmlns               string   `xml:"xmlns,attr"`
		Name                string
		Prefix              string
		KeyMarker           string
		VersionIdMarker     string
		NextKeyMarker       string `xml:",omitempty"`
		NextVersionIdMarker string `xml:",omitempty"`
		Delimiter           string `xml:",omitempty"`
		MaxKeys             int
		EncodingType        string `xml:",omitempty"`
		IsTruncated         bool
		Versions            []version
		CommonPrefixes      []commonPrefix
	}{Xmlns: xmlns, Name: rq.bucket, Prefix: enc(prefix), KeyMarker: enc(key), VersionIdMarker: id, NextKeyMarker: enc(l.NextPath), NextVersionIdMarker: l.NextID,
		Delimiter: delimiter, MaxKeys: most, EncodingType: encoding, IsTruncated: l.NextPath != "", Versions: versions, CommonPrefixes: prefixes})
}
