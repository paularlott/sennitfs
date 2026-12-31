package s3

import (
	"encoding/xml"
	"reflect"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

func lifeRule(s string) []byte {
	if !strings.Contains(s, "<Status>") {
		s = "<Status>Enabled</Status>" + s
	}
	if !strings.Contains(s, "<Filter") && !strings.Contains(s, "<Prefix") {
		s += "<Filter/>"
	}
	return []byte("<LifecycleConfiguration xmlns=\"" + xmlns + "\"><Rule>" + s + "</Rule></LifecycleConfiguration>")
}

func TestLifecycle(t *testing.T) {
	g, a := setup(t)
	w := g.user(meta.User{Name: "writer", Grants: []meta.Grant{{Bucket: "bkt", Write: true}}})
	a.fails(404, "NoSuchLifecycleConfiguration", "GET", "/bkt?lifecycle", nil, nil)
	days := "<Expiration><Days>3</Days></Expiration>"
	w.fails(403, "AccessDenied", "PUT", "/bkt?lifecycle", nil, lifeRule(days))
	w.fails(403, "AccessDenied", "DELETE", "/bkt?lifecycle", nil, nil)
	a.fails(404, "NoSuchBucket", "PUT", "/none?lifecycle", nil, lifeRule(days))

	good := []struct {
		text string
		rule meta.LifeRule
	}{
		{days, meta.LifeRule{Days: 3}},
		{"<ID>x</ID><Prefix> a/</Prefix>" + days, meta.LifeRule{ID: "x", Prefix: " a/", Days: 3}},
		{"<Status>Disabled</Status>" + days, meta.LifeRule{Off: true, Days: 3}},
		{"<Expiration><Date>2030-01-02T00:00:00.000Z</Date></Expiration>", meta.LifeRule{Date: 1893542400e9}},
		{"<Expiration><Date>2030-01-02</Date></Expiration>", meta.LifeRule{Date: 1893542400e9}},
		{"<Expiration><ExpiredObjectDeleteMarker>true</ExpiredObjectDeleteMarker></Expiration>", meta.LifeRule{Markers: true}},
		{"<Filter><Prefix>a</Prefix></Filter>" + days, meta.LifeRule{Prefix: "a", Days: 3}},
		{"<Filter><Tag><Key>k</Key><Value>v w</Value></Tag></Filter>" + days, meta.LifeRule{Tags: map[string]string{"k": "v w"}, Days: 3}},
		{"<Filter><ObjectSizeGreaterThan>0</ObjectSizeGreaterThan></Filter>" + days, meta.LifeRule{Min: 1, Days: 3}},
		{"<Filter><ObjectSizeLessThan>9</ObjectSizeLessThan></Filter>" + days, meta.LifeRule{Max: 9, Days: 3}},
		{"<Filter><And><Prefix>a</Prefix><Tag><Key>k</Key><Value/></Tag><Tag><Key>l</Key><Value>1</Value></Tag><ObjectSizeGreaterThan>4</ObjectSizeGreaterThan><ObjectSizeLessThan>9</ObjectSizeLessThan></And></Filter>" + days,
			meta.LifeRule{Prefix: "a", Tags: map[string]string{"k": "", "l": "1"}, Min: 5, Max: 9, Days: 3}},
		{"<NoncurrentVersionExpiration><NoncurrentDays>4</NoncurrentDays><NewerNoncurrentVersions>2</NewerNoncurrentVersions></NoncurrentVersionExpiration><AbortIncompleteMultipartUpload><DaysAfterInitiation>7</DaysAfterInitiation></AbortIncompleteMultipartUpload>",
			meta.LifeRule{OldDays: 4, OldKeep: 2, Uploads: 7}},
	}
	for _, x := range good {
		a.want(200, "PUT", "/bkt?lifecycle", nil, lifeRule(x.text))
		if x.rule.ID == "" {
			x.rule.ID = "rule-1"
		}
		l, err := g.c.Lifecycle(t.Context(), "bkt")
		if err != nil || len(l.Rules) != 1 || !reflect.DeepEqual(l.Rules[0], x.rule) {
			t.Fatalf("%s: %+v %v", x.text, l, err)
		}
		// What it says it has can be given to it again.
		said := w.want(200, "GET", "/bkt?lifecycle", nil, nil).body
		a.want(200, "PUT", "/bkt?lifecycle", nil, said)
		if again := w.want(200, "GET", "/bkt?lifecycle", nil, nil).body; string(again) != string(said) {
			t.Errorf("%s\nand then\n%s", said, again)
		}
	}

	for _, x := range []struct {
		status int
		code   string
		text   string
	}{
		{501, "NotImplemented", days + "<Transition><Days>1</Days><StorageClass>GLACIER</StorageClass></Transition>"},
		{501, "NotImplemented", "<NoncurrentVersionTransition/>"},
		{501, "NotImplemented", days + "<Other/>"},
		{501, "NotImplemented", "<Expiration><Weeks>1</Weeks></Expiration>"},
		{501, "NotImplemented", "<Filter><Owner>a</Owner></Filter>" + days},
		{400, "MalformedXML", "<Status>enabled</Status>" + days},
		{400, "MalformedXML", "<Filter/><Prefix/>" + days},
		{400, "MalformedXML", "<Expiration/>"},
		{400, "MalformedXML", "<Expiration><Days>1</Days><Date>2030-01-02T00:00:00Z</Date></Expiration>"},
		{400, "MalformedXML", days + days},
		{400, "MalformedXML", "<Filter><Prefix>a</Prefix><ObjectSizeLessThan>9</ObjectSizeLessThan></Filter>" + days},
		{400, "MalformedXML", "<Filter><And><Prefix>a</Prefix></And></Filter>" + days},
		{400, "MalformedXML", "<NoncurrentVersionExpiration><NewerNoncurrentVersions>2</NewerNoncurrentVersions></NoncurrentVersionExpiration>"},
		{400, "MalformedXML", "<AbortIncompleteMultipartUpload/>"},
		{400, "InvalidArgument", "<Expiration><Days>0</Days></Expiration>"},
		{400, "InvalidArgument", "<Expiration><Days>-1</Days></Expiration>"},
		{400, "InvalidArgument", "<Expiration><Days></Days></Expiration>"},
		{400, "InvalidArgument", "<Expiration><Date>2030-01-02T01:00:00Z</Date></Expiration>"},
		{400, "InvalidArgument", "<Expiration><Date>soon</Date></Expiration>"},
		{400, "InvalidRequest", "<Expiration><Days>99999</Days></Expiration>"},
		{400, "InvalidRequest", "<Prefix/>"},
		{400, "InvalidRequest", "<Filter><Tag><Key>k</Key><Value>v</Value></Tag></Filter><AbortIncompleteMultipartUpload><DaysAfterInitiation>7</DaysAfterInitiation></AbortIncompleteMultipartUpload>"},
		{400, "InvalidRequest", "<Filter><And><Tag><Key>k</Key><Value>v</Value></Tag><Tag><Key>k</Key><Value>w</Value></Tag></And></Filter>" + days},
	} {
		a.fails(x.status, x.code, "PUT", "/bkt?lifecycle", nil, lifeRule(x.text))
	}
	if b := string(a.want(501, "PUT", "/bkt?lifecycle", nil, lifeRule("<Transition/>")).body); !strings.Contains(b, "--archive-copies") {
		t.Error(b)
	}
	two := "<Rule><ID>a</ID><Status>Enabled</Status><Filter/>" + days + "</Rule>"
	a.fails(400, "InvalidArgument", "PUT", "/bkt?lifecycle", nil, []byte("<LifecycleConfiguration>"+two+two+"</LifecycleConfiguration>"))
	a.fails(400, "MalformedXML", "PUT", "/bkt?lifecycle", nil, []byte("<LifecycleConfiguration/>"))
	if l, _ := g.c.Lifecycle(t.Context(), "bkt"); len(l.Rules) != 1 || l.Rules[0].Uploads != 7 {
		t.Errorf("a refused one changed something: %+v", l)
	}
	a.want(204, "DELETE", "/bkt?lifecycle", nil, nil)
	a.fails(404, "NoSuchLifecycleConfiguration", "GET", "/bkt?lifecycle", nil, nil)
}

// Nothing that is sent has a parser panic, and rules that are taken are written as
// they were read.
func FuzzSettings(f *testing.F) {
	for _, s := range []string{versioningOn, "<Tagging><TagSet><Tag><Key>k</Key><Value>v</Value></Tag></TagSet></Tagging>",
		"<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>2030-01-01T00:00:00Z</RetainUntilDate></Retention>",
		"<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Days>3</Days></DefaultRetention></Rule></ObjectLockConfiguration>",
		string(lifeRule("<Filter><And><Prefix>a&amp;</Prefix><Tag><Key>k</Key><Value>v</Value></Tag><ObjectSizeGreaterThan>4</ObjectSizeGreaterThan></And></Filter><Expiration><Days>3</Days></Expiration>")),
		string(lifeRule("<Expiration><Date>2030-01-02</Date></Expiration><NoncurrentVersionExpiration><NoncurrentDays>4</NoncurrentDays></NoncurrentVersionExpiration>")),
		string(lifeRule("<AbortIncompleteMultipartUpload><DaysAfterInitiation>7</DaysAfterInitiation></AbortIncompleteMultipartUpload>"))} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		e, err := parseXML(data)
		if err != nil {
			return
		}
		readVersioning(e)
		readTags(e)
		readRetention(e)
		readLockRule(e)
		rules, err := readLifecycle(e)
		if err != nil {
			return
		}
		out := struct {
			XMLName xml.Name  `xml:"LifecycleConfiguration"`
			Rules   []ruleXML `xml:"Rule"`
		}{}
		for _, r := range rules {
			out.Rules = append(out.Rules, writeRule(r))
		}
		b, err := xml.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if e, err = parseXML(b); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if again, err := readLifecycle(e); err != nil || !reflect.DeepEqual(rules, again) {
			t.Fatalf("%s\n%+v\n%+v %v", b, rules, again, err)
		}
	})
}
