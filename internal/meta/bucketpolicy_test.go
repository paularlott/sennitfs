package meta

import (
	"strings"
	"testing"
)

func TestPolicyRecord(t *testing.T) {
	x := newSnapState(t)
	is := func(want string) {
		t.Helper()
		x.view(func(v *View) {
			p, err := v.Policy("demo")
			b, _ := v.Bucket("demo")
			if err != nil || p.Text != want || b.Policy != (want != "") || want != "" && p.Snapshots != ".snapshots" {
				t.Errorf("%+v %+v %v", p, b, err)
			}
		})
	}
	is("")
	x.must("bucket-policy", &SetPolicy{Bucket: "demo", Text: "one"}, nil)
	is("one")
	long := strings.Repeat("x", maxPolicy)
	x.must("bucket-policy", &SetPolicy{Bucket: "demo", Text: long}, nil)
	if c := x.do("bucket-policy", &SetPolicy{Bucket: "demo", Text: long + "x"}, nil); c != TooBig {
		t.Error(c)
	}
	if c := x.do("bucket-policy", &SetPolicy{Bucket: "none", Text: "one"}, nil); c != NoBucket {
		t.Error(c)
	}
	is(long)
	x.must("bucket-policy", &SetPolicy{Bucket: "demo"}, nil)
	is("")
	// It goes with the bucket, and a new one of that name has none.
	x.must("bucket-policy", &SetPolicy{Bucket: "demo", Text: "two"}, nil)
	x.must("bucket-delete", &DeleteBucket{Name: "demo"}, nil)
	x.must("bucket-create", &CreateBucket{Name: "demo", Copies: 1}, nil)
	is("")
	x.view(func(v *View) {
		for _, p := range v.Check() {
			t.Error(p)
		}
	})
}
