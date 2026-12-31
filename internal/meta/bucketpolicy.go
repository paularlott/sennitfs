package meta

import (
	"maps"
	"slices"
)

// A bucket's policy says who else may use it over S3, and who may not. The masters
// only keep the text: S3 servers go by it, see internal/policy, and nothing else
// does.

const kPolicy = 'a' // bucket id8 -> the text

const maxPolicy = 20 << 10

type (
	// SetPolicy replaces the policy. With no text the bucket has none.
	SetPolicy struct {
		Bucket string `msgpack:"b"`
		Text   string `msgpack:"t,omitempty"`
	} // Bucket
	QPolicy struct { // "policy" -> Policy
		Bucket string
	}
	Policy struct {
		Text      string `msgpack:"t,omitempty"`
		Snapshots string `msgpack:"s,omitempty"` // the name of the folder with snapshots, with a text
	}
)

func policyKey(bucket uint32) []byte { return key(kPolicy, be8(uint64(bucket))) }

func setPolicy(t *tx, r *SetPolicy) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	switch {
	case !ok:
		return nil, errf(NoBucket, "%s", r.Bucket)
	case len(r.Text) > maxPolicy:
		return nil, errf(TooBig, "a policy can have %d bytes", maxPolicy)
	case r.Text == "":
		t.del(policyKey(b.ID))
	default:
		t.put(policyKey(b.ID), []byte(r.Text))
	}
	b.Policy = r.Text != ""
	t.in(b.ID)
	t.save(key(kBucket, []byte(b.Name)), b)
	(&View{t: t}).fill(b)
	return b, nil
}

// Policy returns a bucket's policy, without a text if it has none.
func (v *View) Policy(bucket string) (*Policy, error) {
	b, ok := v.t.bucket(bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", bucket)
	}
	if !b.Policy {
		return &Policy{}, nil
	}
	x, ok := v.t.get(policyKey(b.ID))
	if !ok { // rather than having none
		return nil, errf(Internal, "the policy of bucket %s is missing", bucket)
	}
	return &Policy{Text: string(x), Snapshots: b.SnapshotFolder()}, nil
}

func (v *View) checkPolicies(bad func(*Error)) {
	has := map[uint32]bool{}
	v.t.scan(key(kPolicy), nil, false, func(k, _ []byte) bool {
		has[uint32(be8u(k[1:]))] = true
		return true
	})
	for _, b := range all[Bucket](v, kBucket) {
		if has[b.ID] != b.Policy {
			bad(errf(Internal, "bucket %s says whether it has a policy: %v, and that is wrong", b.Name, b.Policy))
		}
		delete(has, b.ID)
	}
	for _, id := range slices.Sorted(maps.Keys(has)) {
		bad(errf(Internal, "there is a policy of bucket %d, which is missing", id))
	}
}
