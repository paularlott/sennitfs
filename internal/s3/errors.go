package s3

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// s3Error is an error as S3 answers it.
type s3Error struct {
	Status  int
	Code    string
	Message string
}

func (e *s3Error) Error() string { return e.Code + ": " + e.Message }

var (
	errNoACL         = &s3Error{http.StatusBadRequest, "AccessControlListNotSupported", "The bucket does not allow ACLs: use the rights of users, or a bucket policy"}
	errNoPolicy      = &s3Error{http.StatusNotFound, "NoSuchBucketPolicy", "The bucket policy does not exist"}
	errAccessDenied  = &s3Error{http.StatusForbidden, "AccessDenied", "Access Denied"}
	errSignature     = &s3Error{http.StatusForbidden, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided"}
	errNoSuchBucket  = &s3Error{http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist"}
	errNoSuchKey     = &s3Error{http.StatusNotFound, "NoSuchKey", "The specified key does not exist"}
	errNoSuchUpload  = &s3Error{http.StatusNotFound, "NoSuchUpload", "The specified multipart upload does not exist. It may have been aborted or completed"}
	errInvalidPart   = &s3Error{http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found, or its ETag is another"}
	errPartOrder     = &s3Error{http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order"}
	errMalformedXML  = &s3Error{http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema"}
	errIncomplete    = &s3Error{http.StatusBadRequest, "IncompleteBody", "The body is not of the length the headers say"}
	errPrecondition  = &s3Error{http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold"}
	errInvalidRange  = &s3Error{http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable"}
	errMethodAllowed = &s3Error{http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource"}
	errUnavailable   = &s3Error{http.StatusServiceUnavailable, "ServiceUnavailable", "Not enough of the cluster can be reached. Please try again"}
	errUnknown       = &s3Error{http.StatusInternalServerError, "InternalError", "It is not known whether the request was carried out. Please try again"}
	errInternal      = &s3Error{http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again"}
)

func invalid(text string) error { return &s3Error{http.StatusBadRequest, "InvalidArgument", text} }

func notImplemented(what string) error {
	return &s3Error{http.StatusNotImplemented, "NotImplemented", "Not supported by this server: " + what}
}

func mapError(err error) *s3Error {
	var se *s3Error
	if errors.As(err, &se) {
		return se
	}
	var u *client.Unknown
	if errors.As(err, &u) {
		return errUnknown
	}
	var me *meta.Error
	if !errors.As(err, &me) {
		if errors.Is(err, context.DeadlineExceeded) {
			return errUnavailable
		}
		return errInternal
	}
	switch me.Code {
	case meta.NoBucket:
		return errNoSuchBucket
	case meta.NoEntry:
		return errNoSuchKey
	case meta.NotDir:
		return &s3Error{http.StatusConflict, "KeyConflict", "Part of the key's path is an object, so it can't be a folder: " + me.Text}
	case meta.IsDir:
		return &s3Error{http.StatusConflict, "KeyConflict", "There is a folder with this name, so it can't be an object: " + me.Text}
	case meta.NotEmpty:
		return &s3Error{http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty"}
	case meta.Exists:
		return &s3Error{http.StatusConflict, "OperationAborted", "It exists already: " + me.Text}
	case meta.Invalid, meta.CrossBucket:
		return &s3Error{http.StatusBadRequest, "InvalidArgument", me.Text}
	case meta.Quota:
		return &s3Error{http.StatusForbidden, "QuotaExceeded", "There is no room for it: " + me.Text}
	case meta.Full:
		return &s3Error{http.StatusInsufficientStorage, "InsufficientStorage", "There is no room left in the cluster: " + me.Text}
	case meta.TooBig:
		return &s3Error{http.StatusBadRequest, "EntityTooLarge", me.Text}
	case meta.Denied:
		return &s3Error{http.StatusForbidden, "AccessDenied", "Access Denied: " + me.Text}
	case meta.Retained:
		return &s3Error{http.StatusForbidden, "AccessDenied", "Access Denied because object protected by object lock: " + me.Text}
	case meta.ReadOnly:
		return &s3Error{http.StatusForbidden, "AccessDenied", me.Text}
	case meta.Unavailable, meta.NotActive, meta.NeedChunks, meta.NoSession, meta.Locked:
		return errUnavailable
	}
	return errInternal // also Changed and Stale: what was being read or built is gone
}

type errorXML struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	Region    string   `xml:"Region,omitempty"`
	Resource  string   `xml:"Resource,omitempty"`
	RequestID string   `xml:"RequestId"`
}

func (rq *request) errorXML(se *s3Error) *errorXML {
	e := &errorXML{Code: se.Code, Message: se.Message, Resource: rq.r.URL.Path, RequestID: rq.w.Header().Get("X-Amz-Request-Id")}
	if se.Code == "AuthorizationHeaderMalformed" {
		e.Region = rq.s.o.Region // clients sign again with it
	}
	return e
}

// fail answers with an error, and logs what the client isn't told.
func (rq *request) fail(err error) {
	err = rq.aboutMarker(err)
	se := mapError(err)
	rq.logError(se, err)
	switch {
	case se.Status == http.StatusServiceUnavailable:
		rq.w.Header().Set("Retry-After", "1")
	case se.Status == http.StatusMethodNotAllowed:
		rq.w.Header().Set("Allow", "GET, HEAD, PUT, POST, DELETE")
	}
	if rq.r.Method == http.MethodHead {
		rq.w.WriteHeader(se.Status)
		return
	}
	rq.xml(se.Status, rq.errorXML(se))
}

func (rq *request) logError(se *s3Error, err error) {
	if se.Status >= 500 && se.Status != http.StatusNotImplemented && rq.r.Context().Err() == nil {
		rq.s.log.Warn("S3 request failed", "method", rq.r.Method, "path", rq.r.URL.Path, "error", err)
	}
}

func (rq *request) xml(status int, v any) error {
	rq.w.Header().Set("Content-Type", "application/xml")
	rq.w.WriteHeader(status)
	io.WriteString(rq.w, xml.Header)
	xml.NewEncoder(rq.w).Encode(v)
	return nil
}
