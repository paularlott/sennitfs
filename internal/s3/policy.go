package s3

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/policy"
)

// Who may do what. A request needs a right of the user's or something in the
// bucket's policy that allows it, and nothing in the policy may deny it. That holds
// for S3 admins too, but for the policy itself, or nobody could put it right again.

const (
	// policyLasts is how long a server goes by a policy, or by there being none,
	// before it asks again.
	policyLasts = 5 * time.Second
	maxPolicies = 4096
)

type policyEntry struct {
	p  *bucketPolicy // nil for none
	at time.Time
}

type bucketPolicy struct {
	*policy.Policy        // nil for one that can't be read
	snapshots      string // the folder
}

type policyCache struct {
	mu    sync.Mutex
	m     map[string]*policyEntry
	times uint64 // how often something was forgotten
}

func (c *policyCache) forget(bucket string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, bucket)
	c.times++
}

// policy returns that of a bucket, nil for none, or if there is no such bucket.
func (s *server) policy(ctx context.Context, bucket string) (*bucketPolicy, error) {
	c, now := &s.policies, s.now()
	c.mu.Lock()
	e, times := c.m[bucket], c.times
	c.mu.Unlock()
	if e != nil {
		if age := now.Sub(e.at); age >= 0 && age < policyLasts {
			return e.p, nil
		}
	}
	e = &policyEntry{at: now}
	switch x, err := s.c.Policy(ctx, bucket); {
	case meta.CodeOf(err) == meta.NoBucket:
	case err != nil:
		return nil, err
	case x.Text != "":
		e.p = &bucketPolicy{snapshots: x.Snapshots}
		if e.p.Policy, err = policy.Parse([]byte(x.Text), bucket); err != nil {
			// Only if another version has set it. Nobody gets in by that.
			s.log.Error("a bucket's policy isn't understood, so nothing is allowed", "bucket", bucket, "error", err)
			e.p.Policy = nil
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.times == times { // or it may be the one from before
		if len(c.m) >= maxPolicies {
			clear(c.m)
		}
		c.m[bucket] = e
	}
	return e.p, nil
}

// ofVersion is what a policy calls an action when it is about a certain version.
func ofVersion(action, version string) string {
	if version == "" {
		return action
	}
	switch action {
	case "GetObject", "DeleteObject":
		return action + "Version"
	case "GetObjectTagging", "PutObjectTagging", "DeleteObjectTagging":
		return strings.TrimSuffix(action, "Tagging") + "VersionTagging"
	}
	return action
}

// may says whether the request may do something with a bucket or an object of it.
func (rq *request) may(need access, action, bucket, object string) error {
	right := rq.user.Admin || need == read && rq.user.May(bucket, false) || need == write && rq.user.May(bucket, true)
	switch action {
	case "GetBucketPolicy", "PutBucketPolicy", "DeleteBucketPolicy":
		if !right {
			return errAccessDenied
		}
		return nil
	}
	p, err := rq.s.policy(rq.ctx, bucket)
	if err != nil {
		return err
	}
	if p != nil {
		switch p.decide(rq, action, object) {
		case policy.Deny:
			return errAccessDenied
		case policy.Allow:
			return nil
		}
	}
	if !right {
		return errAccessDenied
	}
	return nil
}

func (p *bucketPolicy) decide(rq *request, action, object string) policy.Decision {
	if p.Policy == nil {
		return policy.Deny
	}
	q := &policy.Request{Name: rq.user.Name, Key: rq.user.Key, Action: action, Object: object, Secure: rq.r.TLS != nil}
	if a, err := netip.ParseAddrPort(rq.r.RemoteAddr); err == nil {
		q.IP = a.Addr()
	}
	for name, v := range map[string]**string{"prefix": &q.Prefix, "delimiter": &q.Delimiter} {
		if rq.q.Has(name) {
			s := rq.q.Get(name)
			*v = &s
		}
	}
	d := p.Decide(q)

	// What is in a snapshot is held to what is denied of the file it is of, and is
	// never opened by a policy: who lets all read a bucket may not think of what
	// was deleted from it.
	name, isList := object, object == "" && q.Prefix != nil
	if isList {
		name = *q.Prefix
	}
	if name != p.snapshots && !strings.HasPrefix(name, p.snapshots+"/") || d == policy.Deny {
		return d
	}
	_, name, _ = strings.Cut(strings.TrimPrefix(strings.TrimPrefix(name, p.snapshots), "/"), "/")
	if isList {
		q.Prefix = &name
	} else {
		q.Object = name
	}
	if p.Decide(q) == policy.Deny {
		return policy.Deny
	}
	return policy.Nothing
}

// permit says whether the request may do an operation, with all that its headers
// ask for.
func (rq *request) permit(o *operation) error {
	if o.action == "" {
		return nil // it sees to that itself
	}
	h := rq.r.Header
	actions := []string{ofVersion(o.action, rq.q.Get("versionId"))}
	if o == opPut || o == opCopy || o == opStartUpload {
		if h.Get(hTags) != "" {
			actions = append(actions, "PutObjectTagging")
		}
		if h.Get("X-Amz-Object-Lock-Mode") != "" || h.Get("X-Amz-Object-Lock-Retain-Until-Date") != "" {
			actions = append(actions, "PutObjectRetention")
		}
		if h.Get("X-Amz-Object-Lock-Legal-Hold") != "" {
			actions = append(actions, "PutObjectLegalHold")
		}
	}
	for _, a := range actions {
		if err := rq.may(o.access, a, rq.bucket, rq.object); err != nil {
			return err
		}
	}
	if h.Get(hBypass) != "" && !strings.EqualFold(h.Get(hBypass), "false") {
		return rq.may(admin, "BypassGovernanceRetention", rq.bucket, rq.object)
	}
	return nil
}

// hide has somebody who may read an object but not list the bucket not learn which
// ones there are, as S3 does.
func (rq *request) hide(o *operation, err error) error {
	if err == nil || o.access != read || rq.object == "" || !rq.hides(rq.bucket, err) {
		return err
	}
	rq.w.Header().Del(hVersion)
	rq.w.Header().Del(hMarker)
	return errAccessDenied
}

// hides says whether an error tells that something is missing to one who may not
// know.
func (rq *request) hides(bucket string, err error) bool {
	return mapError(err).Status == http.StatusNotFound && rq.may(read, "ListBucket", bucket, "") == errAccessDenied
}

// ---- the policy itself

func (rq *request) policy() error {
	p, err := rq.s.c.Policy(rq.ctx, rq.bucket)
	if err != nil {
		return err
	}
	if p.Text == "" {
		return errNoPolicy
	}
	rq.w.Header().Set("Content-Type", "application/json")
	_, err = io.WriteString(rq.w, p.Text)
	return err
}

func (rq *request) setPolicy() error {
	b, err := rq.body(true)
	if err != nil {
		return err
	}
	text, err := io.ReadAll(io.LimitReader(b, policy.MaxSize+1))
	if err != nil {
		return err
	}
	if _, err := policy.Parse(text, rq.bucket); err != nil {
		return &s3Error{http.StatusBadRequest, "MalformedPolicy", "The policy can't be used: " + err.Error()}
	}
	return rq.changePolicy(string(text))
}

func (rq *request) deletePolicy() error { return rq.changePolicy("") }

func (rq *request) changePolicy(text string) error {
	_, err := rq.s.c.SetPolicy(rq.ctx, rq.bucket, text)
	rq.s.policies.forget(rq.bucket) // also if it isn't known whether it was changed
	if err != nil {
		return err
	}
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

// ---- ACLs
//
// There are none, as in a bucket of S3 whose "object ownership" is "bucket owner
// enforced", the default there: what they would say can be asked for, and only what
// is so anyway can be set.

// asksACL says whether a header asks for an ACL that would make a difference.
func asksACL(name, value string) bool {
	switch {
	case value == "":
		return false
	case name == "x-amz-acl":
		return value != "private" && value != "bucket-owner-full-control"
	}
	return strings.HasPrefix(name, "x-amz-grant-")
}

func noACL(*request) error { return errNoACL }

func (rq *request) bucketACL() error {
	if _, err := rq.s.c.Bucket(rq.ctx, rq.bucket); err != nil {
		return err
	}
	return rq.acl()
}

func (rq *request) objectACL() error {
	version, err := rq.version()
	if err != nil {
		return err
	}
	if _, err := rq.lookup(rq.bucket, rq.object, version, meta.MayRead); err != nil {
		return err
	}
	return rq.acl()
}

func (rq *request) acl() error {
	who := &owner{"bucket-owner", "bucket-owner"}
	type grantee struct {
		XSI  string `xml:"xmlns:xsi,attr"`
		Type string `xml:"xsi:type,attr"`
		*owner
	}
	return rq.xml(http.StatusOK, struct {
		XMLName    xml.Name `xml:"AccessControlPolicy"`
		Xmlns      string   `xml:"xmlns,attr"`
		Owner      *owner
		Grantee    grantee `xml:"AccessControlList>Grant>Grantee"`
		Permission string  `xml:"AccessControlList>Grant>Permission"`
	}{Xmlns: xmlns, Owner: who, Grantee: grantee{"http://www.w3.org/2001/XMLSchema-instance", "CanonicalUser", who}, Permission: "FULL_CONTROL"})
}
