// Package policy reads and applies bucket policies of S3, as far as SennitFS knows
// them. What it doesn't know it refuses: a condition that is passed over would let
// somebody in who was to be kept out.
package policy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
)

// MaxSize is how long a policy can be, as with S3.
const MaxSize = 20 << 10

// Decision is what a policy says about a request.
type Decision int

const (
	Nothing Decision = iota
	Allow
	Deny // which counts more than anything that allows it
)

// Request is what is asked for.
type Request struct {
	Name, Key string // the user's, both "" for a request that isn't signed
	Action    string // without "s3:", as in Actions
	Object    string // "" for the bucket
	IP        netip.Addr
	Secure    bool    // by TLS
	Prefix    *string // of a list, nil if none was given
	Delimiter *string
}

// Policy is one that was read.
type Policy struct{ statements []statement }

type statement struct {
	deny       bool
	everybody  bool
	names      []string // of users
	keys       []string // access keys
	actions    []string // patterns, in lower case
	bucket     bool     // the bucket itself is meant
	objects    []string // patterns
	conditions []condition
}

type condition struct {
	op, key string
	values  []string
	nets    []netip.Prefix
}

// kind is what an action is done to, and whether a policy can allow it.
type kind struct{ object, Admin, list bool }

// Actions has all that the S3 server asks about.
var Actions = map[string]kind{
	"ListBucket":                       {list: true},
	"ListBucketVersions":               {list: true},
	"ListBucketMultipartUploads":       {list: true},
	"GetBucketLocation":                {},
	"GetBucketVersioning":              {},
	"PutBucketVersioning":              {Admin: true},
	"GetLifecycleConfiguration":        {},
	"PutLifecycleConfiguration":        {Admin: true},
	"GetBucketObjectLockConfiguration": {},
	"PutBucketObjectLockConfiguration": {Admin: true},
	"GetBucketPolicy":                  {Admin: true},
	"PutBucketPolicy":                  {Admin: true},
	"DeleteBucketPolicy":               {Admin: true},
	"GetBucketAcl":                     {},
	"PutBucketAcl":                     {Admin: true},
	"DeleteBucket":                     {Admin: true},

	"GetObject":                  {object: true},
	"GetObjectVersion":           {object: true},
	"GetObjectAcl":               {object: true},
	"GetObjectTagging":           {object: true},
	"GetObjectVersionTagging":    {object: true},
	"GetObjectRetention":         {object: true},
	"GetObjectLegalHold":         {object: true},
	"PutObject":                  {object: true},
	"PutObjectAcl":               {object: true},
	"PutObjectTagging":           {object: true},
	"PutObjectVersionTagging":    {object: true},
	"PutObjectRetention":         {object: true},
	"PutObjectLegalHold":         {object: true},
	"DeleteObject":               {object: true},
	"DeleteObjectVersion":        {object: true},
	"DeleteObjectTagging":        {object: true},
	"DeleteObjectVersionTagging": {object: true},
	"BypassGovernanceRetention":  {object: true, Admin: true},
	"AbortMultipartUpload":       {object: true},
	"ListMultipartUploadParts":   {object: true},
}

func bad(format string, a ...any) error { return fmt.Errorf(format, a...) }

// Parse reads a policy of a bucket. The error says what isn't right with it.
func Parse(data []byte, bucket string) (*Policy, error) {
	if len(data) > MaxSize {
		return nil, bad("the policy is longer than %d bytes", MaxSize)
	}
	doc, err := read(data)
	if err != nil {
		return nil, err
	}
	top, ok := doc.(object)
	if !ok {
		return nil, bad("a policy is an object with Version and Statement")
	}
	if err := top.only("the policy", "Version", "Id", "Statement"); err != nil {
		return nil, err
	}
	if v, ok := top.get("Version"); ok && v != "2012-10-17" && v != "2008-10-17" {
		return nil, bad("Version has to be 2012-10-17")
	}
	if v, ok := top.get("Id"); ok {
		if _, text := v.(string); !text {
			return nil, bad("Id has to be a text")
		}
	}
	v, _ := top.get("Statement")
	list, many := v.([]any)
	if !many {
		list = []any{v}
	}
	if len(list) == 0 || v == nil {
		return nil, bad("Statement is missing")
	}
	p := &Policy{}
	for n, x := range list {
		o, ok := x.(object)
		if !ok {
			return nil, bad("statement %d isn't an object", n+1)
		}
		s, err := readStatement(o, bucket)
		if err != nil {
			return nil, bad("statement %d: %v", n+1, err)
		}
		p.statements = append(p.statements, *s)
	}
	return p, nil
}

func readStatement(o object, bucket string) (*statement, error) {
	if err := o.only("a statement", "Sid", "Effect", "Principal", "Action", "Resource", "Condition"); err != nil {
		return nil, err
	}
	s := &statement{}
	if v, ok := o.get("Sid"); ok {
		if _, text := v.(string); !text {
			return nil, bad("Sid has to be a text")
		}
	}
	switch v, _ := o.get("Effect"); v {
	case "Allow":
	case "Deny":
		s.deny = true
	default:
		return nil, bad("Effect has to be Allow or Deny")
	}
	v, _ := o.get("Principal")
	if err := s.readPrincipal(v); err != nil {
		return nil, err
	}

	v, _ = o.get("Resource")
	resources, err := texts("Resource", v)
	if err != nil {
		return nil, err
	}
	for _, r := range resources {
		rest, ok := strings.CutPrefix(r, "arn:aws:s3:::"+bucket)
		object, slash := strings.CutPrefix(rest, "/")
		switch {
		case strings.Contains(r, "${"):
			return nil, bad("Resource %q: variables aren't supported", r)
		case !ok || rest != "" && !slash || slash && object == "":
			return nil, bad("Resource %q: it has to be arn:aws:s3:::%s, or that with / and a key, which can have * and ? in it", r, bucket)
		case slash:
			s.objects = append(s.objects, object)
		default:
			s.bucket = true
		}
	}

	v, _ = o.get("Action")
	actions, err := texts("Action", v)
	if err != nil {
		return nil, err
	}
	conditions, _ := o.get("Condition")
	if s.conditions, err = readConditions(conditions); err != nil {
		return nil, err
	}
	lists := slices.ContainsFunc(s.conditions, func(c condition) bool { return strings.HasPrefix(c.key, "s3:") })
	for _, a := range actions {
		pattern := "*"
		if a != "*" {
			if len(a) < 4 || !strings.EqualFold(a[:3], "s3:") {
				return nil, bad("Action %q: it has to begin with s3:", a)
			}
			pattern = strings.ToLower(a[3:])
		}
		known, fits, given := 0, false, false
		for name, k := range Actions { // any order: all are looked at
			if !match(pattern, strings.ToLower(name)) {
				continue
			}
			known++
			fits = fits || k.object && len(s.objects) > 0 || !k.object && s.bucket
			given = given || !k.Admin
			if lists && !k.list {
				return nil, bad("Action %q: conditions on s3:prefix and s3:delimiter are only for ListBucket, ListBucketVersions and ListBucketMultipartUploads, in a statement of their own", a)
			}
		}
		switch {
		case known == 0:
			return nil, bad("Action %q isn't known here", a)
		case !fits:
			return nil, bad("Action %q fits none of the resources: some are of the bucket, arn:aws:s3:::%s, and others of objects, arn:aws:s3:::%s/*", a, bucket, bucket)
		case !given && !s.deny:
			return nil, bad("Action %q is for S3 admins, and a policy can't allow it to others", a)
		}
		s.actions = append(s.actions, pattern)
	}
	return s, nil
}

func (s *statement) readPrincipal(v any) error {
	const how = `Principal has to be "*", or {"AWS": ...} with "*", access keys, or users like "arn:aws:iam:::user/anna"`
	if v == "*" {
		s.everybody = true
		return nil
	}
	o, ok := v.(object)
	if !ok {
		return bad(how)
	}
	if err := o.only("Principal", "AWS"); err != nil {
		return err
	}
	who, _ := o.get("AWS")
	l, err := texts("Principal", who)
	if err != nil {
		return err
	}
	for _, x := range l {
		rest, arn := strings.CutPrefix(x, "arn:aws:iam::")
		switch {
		case x == "*":
			s.everybody = true
		case arn:
			account, name, ok := strings.Cut(rest, ":user/")
			if !ok || name == "" || strings.Trim(account, "0123456789") != "" || strings.ContainsAny(name, "*?") {
				return bad("Principal %q: a user is written like arn:aws:iam:::user/anna", x)
			}
			s.names = append(s.names, name)
		case x == "" || strings.ContainsAny(x, "*?:/ "):
			return bad(how)
		default:
			s.keys = append(s.keys, x)
		}
	}
	return nil
}

// Conditions that can be used, with the keys each is for.
var (
	textKeys = []string{"aws:username", "s3:prefix", "s3:delimiter"}
	ops      = map[string][]string{
		"StringEquals": textKeys, "StringNotEquals": textKeys, "StringEqualsIgnoreCase": textKeys, "StringNotEqualsIgnoreCase": textKeys,
		"StringLike": textKeys, "StringNotLike": textKeys,
		"IpAddress": {"aws:SourceIp"}, "NotIpAddress": {"aws:SourceIp"},
		"Bool": {"aws:SecureTransport"},
	}
)

func readConditions(v any) (out []condition, err error) {
	if v == nil {
		return nil, nil
	}
	o, ok := v.(object)
	if !ok || len(o) == 0 {
		return nil, bad(`Condition has to be like {"IpAddress": {"aws:SourceIp": "10.0.0.0/8"}}`)
	}
	for _, x := range o {
		fits, known := ops[x.name]
		if !known {
			return nil, bad("Condition %q isn't supported", x.name)
		}
		in, ok := x.value.(object)
		if !ok || len(in) == 0 {
			return nil, bad("Condition %s has to say of what", x.name)
		}
		for _, y := range in {
			n := slices.IndexFunc(fits, func(k string) bool { return strings.EqualFold(k, y.name) })
			if n < 0 {
				return nil, bad("Condition %s of %q isn't supported, only of %s", x.name, y.name, strings.Join(fits, ", "))
			}
			c := condition{op: x.name, key: fits[n]}
			value := y.value
			if b, is := value.(bool); is && c.op == "Bool" {
				value = fmt.Sprint(b)
			}
			if c.values, err = texts("Condition "+c.key, value); err != nil {
				return nil, err
			}
			for _, t := range c.values {
				switch {
				case strings.Contains(t, "${"):
					return nil, bad("Condition %s %q: variables aren't supported", c.key, t)
				case c.op == "Bool" && t != "true" && t != "false":
					return nil, bad("Condition %s has to be true or false", c.key)
				case c.key == "aws:SourceIp":
					p, err := readNet(t)
					if err != nil {
						return nil, err
					}
					c.nets = append(c.nets, p)
				}
			}
			out = append(out, c)
		}
	}
	return out, nil
}

func readNet(s string) (netip.Prefix, error) {
	if a, err := netip.ParseAddr(s); err == nil && a.Zone() == "" && !a.Is4In6() {
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil || p.Addr().Is4In6() {
		return p, bad("Condition aws:SourceIp %q: it is an address, or a range like 10.0.0.0/8", s)
	}
	return p.Masked(), nil
}

// ---- applying it

// Decide says what the policy has to say about a request.
func (p *Policy) Decide(r *Request) Decision {
	d := Nothing
	k, known := Actions[r.Action]
	action := strings.ToLower(r.Action)
	for n := range p.statements {
		s := &p.statements[n]
		if !known && !s.deny {
			continue
		}
		if !s.isFor(r) || !s.has(k, action, r.Object) || !s.holds(r) {
			continue
		}
		if s.deny {
			return Deny
		}
		if !k.Admin {
			d = Allow
		}
	}
	return d
}

func (s *statement) isFor(r *Request) bool {
	return s.everybody || r.Key != "" && (slices.Contains(s.names, r.Name) || slices.Contains(s.keys, r.Key))
}

func (s *statement) has(k kind, action, object string) bool {
	if !slices.ContainsFunc(s.actions, func(p string) bool { return match(p, action) }) {
		return false
	}
	if !k.object {
		return s.bucket
	}
	return slices.ContainsFunc(s.objects, func(p string) bool { return match(p, object) })
}

func (s *statement) holds(r *Request) bool {
	for _, c := range s.conditions {
		if !c.holds(r) {
			return false
		}
	}
	return true
}

// holds says whether one of the values is right, or none of them for a "Not". As
// with S3, something that the request doesn't have is like no value there is.
func (c *condition) holds(r *Request) bool {
	op, not := strings.CutPrefix(c.op, "Not")
	if !not {
		if op, not = strings.CutPrefix(c.op, "StringNot"); not {
			op = "String" + op
		}
	}
	if op == "Bool" {
		return slices.Contains(c.values, fmt.Sprint(r.Secure))
	}
	if op == "IpAddress" {
		ip := r.IP.Unmap().WithZone("")
		in := ip.IsValid() && slices.ContainsFunc(c.nets, func(n netip.Prefix) bool { return n.Contains(ip) })
		return in != not
	}
	var has *string
	switch c.key {
	case "aws:username":
		if r.Key != "" {
			has = &r.Name
		}
	case "s3:prefix":
		has = r.Prefix
	case "s3:delimiter":
		has = r.Delimiter
	}
	if has == nil {
		return not
	}
	is := slices.ContainsFunc(c.values, func(v string) bool {
		switch op {
		case "StringLike":
			return match(v, *has)
		case "StringEqualsIgnoreCase":
			return strings.EqualFold(v, *has)
		}
		return v == *has
	})
	return is != not
}

// match says whether a text is as a pattern has it, with * for any number of
// characters and ? for one.
func match(pattern, s string) bool {
	p, i := 0, 0
	star, back := -1, 0
	for i < len(s) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, back = p, i
			p++
		case p < len(pattern) && pattern[p] == '?':
			p++
			i++
			for i < len(s) && s[i]&0xc0 == 0x80 { // the rest of the character
				i++
			}
		case p < len(pattern) && pattern[p] == s[i]:
			p++
			i++
		case star >= 0:
			back++
			p, i = star+1, back
		default:
			return false
		}
	}
	return strings.Trim(pattern[p:], "*") == ""
}

// ---- reading JSON
//
// encoding/json takes the last of two fields with the same name, and their names
// in any case. A policy that has something twice is refused instead.

type field struct {
	name  string
	value any
}

type object []field

func (o object) get(name string) (any, bool) {
	for _, f := range o {
		if f.name == name {
			return f.value, true
		}
	}
	return nil, false
}

func (o object) only(where string, names ...string) error {
	for _, f := range o {
		if !slices.Contains(names, f.name) {
			return bad("%q in %s isn't supported", f.name, where)
		}
	}
	return nil
}

const maxDepth = 8

func read(data []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	v, err := readValue(d, 0)
	if err == nil {
		if _, more := d.Token(); more != io.EOF {
			err = bad("there is something after the policy")
		}
	}
	return v, err
}

func readValue(d *json.Decoder, depth int) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, bad("the policy isn't JSON: %v", err)
	}
	c, ok := t.(json.Delim)
	if !ok {
		if t == nil {
			return nil, bad("null isn't supported")
		}
		return t, nil
	}
	if depth == maxDepth {
		return nil, bad("the policy is too deep")
	}
	if c == '[' {
		l := []any{}
		for d.More() {
			v, err := readValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			l = append(l, v)
		}
		_, err := d.Token()
		return l, err
	}
	o := object{}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, bad("the policy isn't JSON: %v", err)
		}
		name, _ := k.(string)
		if _, twice := o.get(name); twice {
			return nil, bad("%q is there twice", name)
		}
		v, err := readValue(d, depth+1)
		if err != nil {
			return nil, err
		}
		o = append(o, field{name, v})
	}
	if _, err := d.Token(); err != nil {
		return nil, bad("the policy isn't JSON: %v", err)
	}
	return o, nil
}

// texts reads one text or a list of them.
func texts(what string, v any) ([]string, error) {
	if s, ok := v.(string); ok {
		return []string{s}, nil
	}
	l, ok := v.([]any)
	if !ok || len(l) == 0 {
		return nil, bad("%s has to be a text, or a list of them", what)
	}
	var out []string
	for _, x := range l {
		s, ok := x.(string)
		if !ok {
			return nil, bad("%s has to be a text, or a list of them", what)
		}
		out = append(out, s)
	}
	return out, nil
}
