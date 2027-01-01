package meta

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Show writes what a rule does, and to which objects.
func (r *LifeRule) Show() (what, which string) {
	var l []string
	add := func(yes bool, s string, a ...any) {
		if yes {
			l = append(l, fmt.Sprintf(s, a...))
		}
	}
	add(r.Days > 0, "delete files after %s", days(r.Days))
	add(r.Date > 0, "delete files from %s on", time.Unix(0, r.Date).UTC().Format(time.DateOnly))
	add(r.Markers, "remove delete markers that have no versions left")
	if r.OldKeep > 0 {
		add(true, "delete old versions after %s except the newest %d", days(r.OldDays), r.OldKeep)
	} else {
		add(r.OldDays > 0, "delete old versions after %s", days(r.OldDays))
	}
	add(r.Uploads > 0, "delete unfinished uploads after %s", days(r.Uploads))
	what, l = strings.Join(l, ", "), nil
	add(r.Prefix != "", "%s*", r.Prefix)
	for _, k := range slices.Sorted(maps.Keys(r.Tags)) {
		add(true, "%s=%s", k, r.Tags[k])
	}
	add(r.Min > 0, "from %d bytes", r.Min)
	add(r.Max > 0, "under %d bytes", r.Max)
	return what, cmp.Or(strings.Join(l, ", "), "all")
}

func days(n uint32) string {
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprint(n, " days")
}
