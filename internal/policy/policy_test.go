package policy

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func one(s string) string {
	return `{"Version":"2012-10-17","Statement":[{` + s + `}]}`
}

const all = `"Principal":"*","Action":"s3:*","Resource":["arn:aws:s3:::bkt","arn:aws:s3:::bkt/*"]`

func TestDecide(t *testing.T) {
	text := func(s string) *string { return &s }
	anna := Request{Name: "anna", Key: "K1", Action: "GetObject", Object: "a/b", IP: netip.MustParseAddr("10.1.2.3")}
	with := func(fn func(r *Request)) Request { r := anna; fn(&r); return r }
	nobody := with(func(r *Request) { r.Name, r.Key = "", "" })
	list := with(func(r *Request) { r.Action, r.Object = "ListBucket", "" })
	home := with(func(r *Request) { r.Action, r.Object, r.Prefix = "ListBucket", "", text("home/x") })
	get := `"Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt/a/*"`
	lists := `"Principal":"*","Action":"s3:ListBucket","Resource":"arn:aws:s3:::bkt"`
	for _, x := range []struct {
		policy string
		r      Request
		want   Decision
	}{
		{one(`"Effect":"Allow",` + all), anna, Allow},
		{one(`"Effect":"Allow",` + all), nobody, Allow},
		{one(`"Effect":"Deny",` + all), anna, Deny},
		{`{"Statement":{"Effect":"Allow",` + all + `}}`, anna, Allow},
		{`{"Statement":[{"Effect":"Allow",` + all + `},{"Effect":"Deny","Principal":{"AWS":"K1"},` + get + `}]}`, anna, Deny},
		{`{"Statement":[{"Effect":"Allow",` + all + `},{"Effect":"Deny","Principal":{"AWS":"K2"},` + get + `}]}`, anna, Allow},
		{one(`"Effect":"Allow","Principal":{"AWS":["K2","arn:aws:iam:::user/anna"]},` + get), anna, Allow},
		{one(`"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::123456789012:user/bob"},` + get), anna, Nothing},
		{one(`"Effect":"Allow","Principal":{"AWS":"*"},` + get), nobody, Allow},
		{one(`"Effect":"Allow","Principal":{"AWS":"anna"},` + get), anna, Nothing}, // it is a key, and not a name
		{one(`"Effect":"Allow","Principal":"*",` + get), with(func(r *Request) { r.Object = "b" }), Nothing},
		{one(`"Effect":"Allow","Principal":"*",` + get), with(func(r *Request) { r.Action = "GetObjectVersion" }), Nothing},
		{one(`"Effect":"Allow","Principal":"*","Action":"S3:getobject*","Resource":"arn:aws:s3:::bkt/?/b"`), with(func(r *Request) { r.Action = "GetObjectVersion" }), Allow},
		// Objects aren't the bucket, nor the other way around.
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::bkt/*"`), list, Nothing},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), anna, Nothing},
		// What only admins may do, a policy can take from them but not give.
		{one(`"Effect":"Allow",` + all), with(func(r *Request) { r.Action, r.Object = "PutBucketPolicy", "" }), Nothing},
		{one(`"Effect":"Allow",` + all), with(func(r *Request) { r.Action = "BypassGovernanceRetention" }), Nothing},
		{one(`"Effect":"Deny",` + all), with(func(r *Request) { r.Action, r.Object = "DeleteBucket", "" }), Deny},
		{one(`"Effect":"Allow",` + all), with(func(r *Request) { r.Action = "Unknown" }), Nothing},

		{one(`"Effect":"Allow",` + all + `,"Condition":{"IpAddress":{"aws:SourceIp":["192.168.0.0/16","10.1.0.0/16"]}}`), anna, Allow},
		{one(`"Effect":"Allow",` + all + `,"Condition":{"IpAddress":{"aws:sourceip":"10.1.2.3"}}`), anna, Allow},
		{one(`"Effect":"Allow",` + all + `,"Condition":{"IpAddress":{"aws:SourceIp":"10.1.0.0/16"}}`), with(func(r *Request) { r.IP = netip.MustParseAddr("::ffff:10.1.9.9") }), Allow},
		{one(`"Effect":"Allow",` + all + `,"Condition":{"IpAddress":{"aws:SourceIp":"10.2.0.0/16"}}`), anna, Nothing},
		{one(`"Effect":"Deny",` + all + `,"Condition":{"NotIpAddress":{"aws:SourceIp":"10.2.0.0/16"}}`), anna, Deny},
		{one(`"Effect":"Deny",` + all + `,"Condition":{"NotIpAddress":{"aws:SourceIp":["10.2.0.0/16","10.1.0.0/16"]}}`), anna, Nothing},
		{one(`"Effect":"Deny",` + all + `,"Condition":{"NotIpAddress":{"aws:SourceIp":"10.1.0.0/16"}}`), with(func(r *Request) { r.IP = netip.Addr{} }), Deny},
		{one(`"Effect":"Deny",` + all + `,"Condition":{"Bool":{"aws:SecureTransport":"false"}}`), anna, Deny},
		{one(`"Effect":"Deny",` + all + `,"Condition":{"Bool":{"aws:SecureTransport":false}}`), with(func(r *Request) { r.Secure = true }), Nothing},
		{one(`"Effect":"Allow",` + all + `,"Condition":{"StringEquals":{"aws:username":["bob","anna"]}}`), anna, Allow},
		{one(`"Effect":"Allow",` + all + `,"Condition":{"StringEquals":{"aws:username":""}}`), nobody, Nothing},
		{one(`"Effect":"Deny",` + all + `,"Condition":{"StringNotEquals":{"aws:username":"anna"}}`), nobody, Deny},
		{one(`"Effect":"Deny",` + all + `,"Condition":{"StringNotEqualsIgnoreCase":{"aws:username":"ANNA"}}`), anna, Nothing},
		// All conditions have to hold.
		{one(`"Effect":"Allow",` + all + `,"Condition":{"IpAddress":{"aws:SourceIp":"10.1.0.0/16"},"Bool":{"aws:SecureTransport":"true"}}`), anna, Nothing},

		{one(`"Effect":"Allow",` + lists + `,"Condition":{"StringLike":{"s3:prefix":["","home/*"]}}`), home, Allow},
		{one(`"Effect":"Allow",` + lists + `,"Condition":{"StringLike":{"s3:prefix":["","home/*"]}}`), list, Nothing},
		{one(`"Effect":"Deny",` + lists + `,"Condition":{"StringNotLike":{"s3:prefix":"home/*"}}`), list, Deny},
		{one(`"Effect":"Deny",` + lists + `,"Condition":{"StringNotLike":{"s3:prefix":"home/*"}}`), home, Nothing},
		{one(`"Effect":"Allow",` + lists + `,"Condition":{"StringEquals":{"s3:prefix":"home/*"}}`), home, Nothing},
	} {
		p, err := Parse([]byte(x.policy), "bkt")
		if err != nil {
			t.Errorf("%s: %v", x.policy, err)
			continue
		}
		if got := p.Decide(&x.r); got != x.want {
			t.Errorf("%s\nabout %+v: %v, not %v", x.policy, x.r, got, x.want)
		}
	}
}

func TestRefused(t *testing.T) {
	get := `"Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt/*"`
	for _, x := range []struct{ policy, why string }{
		{``, "JSON"}, {`[]`, "object"}, {`{}`, "Statement"}, {`{"Statement":[]}`, "Statement"}, {`{"Statement":[1]}`, "object"}, {`null`, "null"},
		{one(`"Effect":"Allow",`+get) + "x", "after"},
		{`{"Version":"2020-01-01","Statement":{"Effect":"Allow",` + get + `}}`, "Version"},
		{`{"statement":{"Effect":"Allow",` + get + `}}`, "statement"},
		{one(`"Effect":"Allow","Effect":"Deny",` + get), "twice"},
		{one(`"Effect":"allow",` + get), "Effect"},
		{one(get), "Effect"},
		{one(`"Effect":"Allow","Other":1,` + get), "Other"},
		{one(`"Effect":"Allow","NotPrincipal":"*","Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), "NotPrincipal"},
		{one(`"Effect":"Allow","Principal":"*","NotAction":"s3:*","Resource":"arn:aws:s3:::bkt"`), "NotAction"},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:*","NotResource":"arn:aws:s3:::bkt"`), "NotResource"},
		{one(`"Effect":"Allow","Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), "Principal"},
		{one(`"Effect":"Allow","Principal":"anna","Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), "Principal"},
		{one(`"Effect":"Allow","Principal":{"Service":"x"},"Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), "Service"},
		{one(`"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:role/x"},"Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), "Principal"},
		{one(`"Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::user/a*"},"Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), "Principal"},
		{one(`"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:root"},"Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), "Principal"},
		{one(`"Effect":"Allow","Principal":{"AWS":[]},"Action":"s3:*","Resource":"arn:aws:s3:::bkt"`), "Principal"},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:GetObjectTorrent","Resource":"arn:aws:s3:::bkt/*"`), "GetObjectTorrent"},
		{one(`"Effect":"Allow","Principal":"*","Action":"iam:*","Resource":"arn:aws:s3:::bkt/*"`), "iam"},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt"`), "fits none"},
		{one(`"Effect":"Allow","Principal":"*","Action":["s3:GetObject","s3:ListBucket"],"Resource":"arn:aws:s3:::bkt/*"`), "ListBucket"},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:PutBucketPolicy","Resource":"arn:aws:s3:::bkt"`), "admins"},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt2/*"`), "Resource"},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"*"`), "Resource"},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt/"`), "Resource"},
		{one(`"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt/${aws:username}/*"`), "variables"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"DateLessThan":{"aws:CurrentTime":"2030-01-01T00:00:00Z"}}`), "DateLessThan"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"StringEqualsIfExists":{"aws:username":"a"}}`), "IfExists"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"StringLike":{"aws:Referer":"a"}}`), "Referer"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"StringLike":{"aws:username":"${x}"}}`), "variables"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"StringLike":{"s3:prefix":"a"}}`), "prefix"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"IpAddress":{"aws:SourceIp":"10.0.0.0/99"}}`), "SourceIp"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"IpAddress":{"aws:SourceIp":[]}}`), "SourceIp"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"IpAddress":{}}`), "IpAddress"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{}`), "Condition"},
		{one(`"Effect":"Allow",` + get + `,"Condition":{"Bool":{"aws:SecureTransport":"yes"}}`), "true or false"},
		{one(`"Sid":"` + strings.Repeat("x", MaxSize) + `","Effect":"Allow",` + get), "longer"},
		{strings.Repeat("[", 5000), "deep"},
	} {
		if _, err := Parse([]byte(x.policy), "bkt"); err == nil || !strings.Contains(err.Error(), x.why) {
			t.Errorf("%.300s: %v", x.policy, err)
		}
	}
}

func TestMatch(t *testing.T) {
	for _, x := range []struct {
		p, s string
		want bool
	}{{"", "", true}, {"*", "", true}, {"?", "", false}, {"a*b*c", "aXbYbZc", true}, {"a*b", "ab/c", false}, {"a?c", "aäc", true}, {"**", "x", true}, {"*a", "aaab", false}, {"a", "ab", false}} {
		if match(x.p, x.s) != x.want {
			t.Errorf("%q %q", x.p, x.s)
		}
	}
}

func FuzzMatch(f *testing.F) {
	f.Add("a*b?c", "axxbyc")
	f.Fuzz(func(t *testing.T, p, s string) {
		if !utf8.ValidString(p) || !utf8.ValidString(s) || len(p) > 40 || len(s) > 200 {
			return
		}
		q := strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(regexp.QuoteMeta(p))
		if want := regexp.MustCompile(`^(?s:` + q + `)$`).MatchString(s); match(p, s) != want {
			t.Fatalf("%q %q: not %v", p, s, want)
		}
	})
}

// Whatever is sent, reading it doesn't panic, what is taken is JSON, and nobody is
// given what only admins may do.
func FuzzParse(f *testing.F) {
	f.Add([]byte(one(`"Effect":"Allow",` + all)))
	f.Add([]byte(one(`"Sid":"a","Effect":"Deny","Principal":{"AWS":["arn:aws:iam:::user/anna","K"]},"Action":["s3:Get*"],"Resource":["arn:aws:s3:::bkt/a?*"],"Condition":{"NotIpAddress":{"aws:SourceIp":["10.0.0.0/8","::1"]},"Bool":{"aws:SecureTransport":false}}`)))
	f.Add([]byte(one(`"Effect":"Allow","Principal":"*","Action":"s3:List*","Resource":"arn:aws:s3:::bkt","Condition":{"StringLike":{"s3:prefix":["","a/*"]}}`)))
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := Parse(data, "bkt")
		if err != nil {
			return
		}
		if !json.Valid(data) {
			t.Fatal("this isn't JSON")
		}
		for a, k := range Actions {
			if d := p.Decide(&Request{Name: "anna", Key: "K", Action: a, Object: "a/b", IP: netip.MustParseAddr("10.0.0.1")}); d == Allow && k.Admin {
				t.Fatalf("allows %s", a)
			}
		}
	})
}
