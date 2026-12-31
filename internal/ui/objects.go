package ui

import (
	"net/http"

	"github.com/paularlott/sennitfs/internal/meta"
)

// objects is what a bucket does with objects over S3.
type objects struct {
	Versioning string `json:"versioning"` // "off", "on" or "suspended"
	Lock       *lock  `json:"lock"`       // null if objects can't be locked
	Old        int64  `json:"oldVersions"`
	OldBytes   int64  `json:"oldBytes"`
	Policy     bool   `json:"policy"` // it has an S3 bucket policy
}

// lock is the rule for new objects, with no mode for none.
type lock struct {
	Mode string `json:"mode"` // "governance" or "compliance"
	Days uint32 `json:"days"`
}

var lockModes = map[string]uint8{"": 0, "governance": meta.Governance, "compliance": meta.Compliance}

func toObjects(b *meta.Bucket) objects {
	o := objects{Versioning: meta.ShowVersioning(b.Versioning), Old: b.OldVersions, OldBytes: b.OldBytes, Policy: b.Policy}
	if b.Lock != nil {
		o.Lock = &lock{Days: b.Lock.Days + b.Lock.Years*365}
		for name, m := range lockModes {
			if m == b.Lock.Mode {
				o.Lock.Mode = name
			}
		}
	}
	return o
}

// askedObjects is what of it is to change. What isn't given stays.
type askedObjects struct {
	Versioning string `json:"versioning"`
	Lock       *lock  `json:"lock"`
}

func (a *askedObjects) read(bucket string) (*meta.SetObjects, error) {
	r := &meta.SetObjects{Bucket: bucket}
	if a.Versioning != "" && a.Versioning != "off" { // which can't be asked for, only be so
		v, err := meta.ParseVersioning(a.Versioning)
		if err != nil {
			return nil, bad("Versions are on or suspended.")
		}
		r.Versioning = &v
	}
	if a.Lock != nil {
		m, ok := lockModes[a.Lock.Mode]
		if !ok || (m == 0) != (a.Lock.Days == 0) || a.Lock.Days > meta.MaxLockDays {
			return nil, bad("New objects are locked for 1 to 36500 days, in governance or compliance mode.")
		}
		r.Lock = &meta.LockRule{Mode: m, Days: a.Lock.Days}
	}
	return r, nil
}

// deleteVersions deletes the older versions of all objects of a bucket.
func (s *server) deleteVersions(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("bucket")
	deleted, locked, err := s.c.DropVersions(r.Context(), name, "") // as long as it takes
	if err != nil {
		return err
	}
	s.log.Info("ui: old versions deleted", "bucket", name, "deleted", deleted, "locked", locked)
	reply(w, http.StatusOK, struct {
		Deleted int `json:"deleted"`
		Locked  int `json:"locked"`
	}{deleted, locked})
	return nil
}
