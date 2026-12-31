package meta

import "testing"

func TestObjectTexts(t *testing.T) {
	for _, s := range []string{"on", "governance 30d", "compliance 7y", "governance 36500d", "compliance 100y"} {
		l, err := ParseLockRule(s)
		if err != nil || ShowLockRule(l) != s {
			t.Errorf("%q: %+v %v", s, l, err)
		}
	}
	for _, s := range []string{"", "off", "governance", "governance ", "governance  ", "governance d", "governance 0d", "governance 3", "governance 3w", "compliance 101y", "governance 36501d", "x 3d", "governance -1d", "governance 1.5d"} {
		if l, err := ParseLockRule(s); err == nil {
			t.Errorf("%q: %+v", s, l)
		}
	}
	for _, s := range versioningNames {
		if v, err := ParseVersioning(s); err != nil || ShowVersioning(v) != s {
			t.Errorf("%q: %v %v", s, v, err)
		}
	}
	if _, err := ParseVersioning("yes"); err == nil || ShowLockRule(nil) != "off" {
		t.Error("no")
	}
}
