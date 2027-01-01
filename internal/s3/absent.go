package s3

import (
	"encoding/xml"
	"net/http"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
)

// absent are settings that no bucket here has. Asked for, they are missing, as
// they would be from a bucket of S3's: programs look for them before they go on.
// Setting one is refused.
var absent = map[string]*s3Error{
	"cors":              {http.StatusNotFound, "NoSuchCORSConfiguration", "The CORS configuration does not exist"},
	"encryption":        {http.StatusNotFound, "ServerSideEncryptionConfigurationNotFoundError", "The server side encryption configuration was not found"},
	"publicAccessBlock": {http.StatusNotFound, "NoSuchPublicAccessBlockConfiguration", "The public access block configuration was not found"},
	"replication":       {http.StatusNotFound, "ReplicationConfigurationNotFoundError", "The replication configuration was not found"},
	"tagging":           {http.StatusNotFound, "NoSuchTagSet", "The TagSet does not exist"},
	"website":           {http.StatusNotFound, "NoSuchWebsiteConfiguration", "The specified bucket does not have a website configuration"},
}

func (rq *request) absent() error {
	if _, err := rq.s.c.Bucket(rq.ctx, rq.bucket); err != nil {
		return err
	}
	for name, e := range absent {
		if rq.q.Has(name) {
			return e
		}
	}
	return errInternal
}

// attributes answers GetObjectAttributes with what is known. Checksums and the
// sizes of parts aren't kept, and S3 too leaves out what an object doesn't have.
func (rq *request) attributes() error {
	version, err := rq.version()
	if err != nil {
		return err
	}
	var asked []string
	for _, v := range strings.Split(strings.Join(rq.r.Header.Values("X-Amz-Object-Attributes"), ","), ",") {
		if v = strings.TrimSpace(v); !slices.Contains([]string{"ETag", "Checksum", "ObjectParts", "StorageClass", "ObjectSize"}, v) {
			return invalid("Invalid attribute name specified")
		}
		asked = append(asked, v)
	}
	i, err := rq.lookup(rq.bucket, rq.object, version, meta.MayRead)
	if err != nil {
		return err
	}
	out := struct {
		XMLName      xml.Name `xml:"GetObjectAttributesResponse"`
		Xmlns        string   `xml:"xmlns,attr"`
		ETag         string   `xml:",omitempty"`
		StorageClass string   `xml:",omitempty"`
		ObjectSize   *uint64  `xml:",omitempty"`
	}{Xmlns: xmlns}
	for _, v := range asked {
		switch v {
		case "ETag":
			out.ETag = i.Tag()
		case "StorageClass":
			out.StorageClass = "STANDARD"
		case "ObjectSize":
			size := i.Size
			if i.Kind != meta.File {
				size = 0
			}
			out.ObjectSize = &size
		}
	}
	rq.versionHeader(i)
	rq.w.Header().Set("Last-Modified", httpTime(i.Mtime))
	return rq.xml(http.StatusOK, out)
}
