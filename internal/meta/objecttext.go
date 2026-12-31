package meta

import (
	"fmt"
	"strconv"
	"strings"
)

// How the settings for objects are written on the command line and shown.

var versioningNames = []string{"off", "on", "suspended"}

// ShowVersioning writes a bucket's Versioning.
func ShowVersioning(v uint8) string { return versioningNames[min(int(v), len(versioningNames)-1)] }

// ParseVersioning reads it.
func ParseVersioning(s string) (uint8, error) {
	for n, x := range versioningNames {
		if s == x {
			return uint8(n), nil
		}
	}
	return 0, fmt.Errorf("versioning %q: it is on or suspended", s)
}

var lockNames = []string{"", "governance", "compliance"}

// ParseLockRule reads what new objects of a bucket get: "on" for nothing unless
// they ask, or a mode and how long, like "governance 30d" or "compliance 7y".
func ParseLockRule(s string) (*LockRule, error) {
	if s == "on" {
		return &LockRule{}, nil
	}
	mode, span, _ := strings.Cut(strings.TrimSpace(s), " ")
	for n, x := range lockNames {
		if x == "" || x != mode || span == "" {
			continue
		}
		span = strings.TrimSpace(span)
		l := &LockRule{Mode: uint8(n)}
		v, err := strconv.ParseUint(span[:len(span)-1], 10, 32)
		switch unit := span[len(span)-1]; {
		case err != nil || v == 0:
		case unit == 'd' && v <= MaxLockDays:
			l.Days = uint32(v)
			return l, nil
		case unit == 'y' && v <= MaxLockYears:
			l.Years = uint32(v)
			return l, nil
		}
	}
	return nil, fmt.Errorf("object lock %q: it is on, or a mode and how long, like \"governance 30d\" or \"compliance 7y\", up to %d days or %d years", s, MaxLockDays, MaxLockYears)
}

// ShowLockRule writes it like that, "off" for a bucket where nothing can be locked.
func ShowLockRule(l *LockRule) string {
	switch {
	case l == nil:
		return "off"
	case l.Mode == 0 || int(l.Mode) >= len(lockNames):
		return "on"
	case l.Years > 0:
		return fmt.Sprintf("%s %dy", lockNames[l.Mode], l.Years)
	}
	return fmt.Sprintf("%s %dd", lockNames[l.Mode], l.Days)
}
