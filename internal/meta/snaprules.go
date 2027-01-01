package meta

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

var spans = []struct {
	unit string
	name string // of a rule for one of it
	d    time.Duration
}{{"w", "weekly", 7 * 24 * time.Hour}, {"d", "daily", 24 * time.Hour}, {"h", "hourly", time.Hour}, {"m", "", time.Minute}}

// ParseSpan reads a time like 30m, 12h, 7d or 4w.
func ParseSpan(s string) (time.Duration, error) {
	for _, x := range spans {
		if n, ok := strings.CutSuffix(s, x.unit); ok {
			if f, err := strconv.ParseFloat(n, 64); err == nil && f > 0 && f*float64(x.d) < float64(100*365*24*time.Hour) {
				return time.Duration(f * float64(x.d)), nil
			}
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d, nil
	}
	return 0, fmt.Errorf("%q isn't a time like 30m, 12h, 7d or 4w", s)
}

// ShowSpan writes it like that.
func ShowSpan(d time.Duration) string {
	for _, x := range spans {
		if d >= x.d && d%x.d == 0 && (x.unit != "w" || d == x.d || d >= 4*x.d) {
			return fmt.Sprint(int64(d/x.d), x.unit)
		}
	}
	return d.String()
}

// ParseSnapRule reads how often a snapshot is made and how long it is kept, like
// 1h=2d, or daily=30d,lock for one that nobody can delete before.
func ParseSnapRule(s string) (SnapRule, error) {
	var r SnapRule
	s, r.Lock = strings.CutSuffix(s, ",lock")
	every, keep, ok := strings.Cut(s, "=")
	if !ok {
		return SnapRule{}, fmt.Errorf("%q doesn't say how often and for how long, like 1h=2d or daily=30d", s)
	}
	for _, x := range spans {
		if x.name != "" && x.name == every {
			r.Every = int64(x.d)
		}
	}
	if r.Every == 0 {
		d, err := ParseSpan(every)
		if err != nil {
			return r, err
		}
		r.Every = int64(d)
	}
	d, err := ParseSpan(keep)
	r.Keep = int64(d)
	return r, err
}

// ShowSnapRules writes rules like that, the shortest first.
func ShowSnapRules(l []SnapRule) string {
	l = slices.Clone(l)
	slices.SortFunc(l, func(a, b SnapRule) int { return int(max(min(a.Every-b.Every, 1), -1)) })
	var out []string
	for _, r := range l {
		every := ShowSpan(time.Duration(r.Every))
		for _, x := range spans {
			if int64(x.d) == r.Every && x.name != "" {
				every = x.name
			}
		}
		lock := ""
		if r.Lock {
			lock = ",lock"
		}
		out = append(out, every+"="+ShowSpan(time.Duration(r.Keep))+lock)
	}
	return strings.Join(out, " ")
}
