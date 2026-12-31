package ui

import (
	"context"
	"net/http"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// lifeRule is one of the rules by which old objects of a bucket are deleted. What
// the page has no fields for it gives back as it was.
type lifeRule struct {
	Name    string            `json:"name"`
	Off     bool              `json:"off"`
	Prefix  string            `json:"prefix"`
	Tags    map[string]string `json:"tags"`
	Min     uint64            `json:"min"` // bytes
	Max     uint64            `json:"max"`
	Days    uint32            `json:"days"`
	From    string            `json:"from"` // a day, or ""
	Markers bool              `json:"markers"`
	OldDays uint32            `json:"oldDays"`
	OldKeep uint32            `json:"oldKeep"`
	Uploads uint32            `json:"uploads"`
	What    string            `json:"what"` // in words, only to show
	Which   string            `json:"which"`
}

func toRules(l []meta.LifeRule) []lifeRule {
	out := []lifeRule{}
	for _, r := range l {
		x := lifeRule{Name: r.ID, Off: r.Off, Prefix: r.Prefix, Tags: r.Tags, Min: r.Min, Max: r.Max, Days: r.Days, Markers: r.Markers, OldDays: r.OldDays, OldKeep: r.OldKeep, Uploads: r.Uploads}
		if r.Date != 0 {
			x.From = time.Unix(0, r.Date).UTC().Format(time.DateOnly)
		}
		x.What, x.Which = r.Show()
		out = append(out, x)
	}
	return out
}

func (s *server) lifecycle(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	l, err := s.c.Lifecycle(ctx, r.PathValue("bucket"))
	if err != nil {
		return err
	}
	reply(w, http.StatusOK, toRules(l.Rules))
	return nil
}

func (s *server) setLifecycle(w http.ResponseWriter, r *http.Request) error {
	var in []lifeRule
	if err := input(r, &in); err != nil {
		return err
	}
	var rules []meta.LifeRule
	for _, x := range in {
		m := meta.LifeRule{ID: x.Name, Off: x.Off, Prefix: x.Prefix, Tags: x.Tags, Min: x.Min, Max: x.Max, Days: x.Days, Markers: x.Markers, OldDays: x.OldDays, OldKeep: x.OldKeep, Uploads: x.Uploads}
		if x.From != "" {
			t, err := time.Parse(time.DateOnly, x.From)
			if err != nil {
				return bad("A day is written like 2027-12-31.")
			}
			m.Date = t.UnixNano()
		}
		if err := m.Valid(); err != nil {
			return bad("Rule " + x.Name + ": " + err.Text + ".")
		}
		rules = append(rules, m)
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	if _, err := s.c.SetLifecycle(ctx, r.PathValue("bucket"), rules); err != nil {
		return err
	}
	s.log.Info("ui: lifecycle rules set", "bucket", r.PathValue("bucket"), "rules", len(rules))
	reply(w, http.StatusOK, toRules(rules))
	return nil
}
