package meta

import (
	"bytes"
	"strings"
	"testing"
)

func TestPassword(t *testing.T) {
	a, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := HashPassword("correct horse")
	if bytes.Equal(a, b) || bytes.Contains(a, []byte("horse")) {
		t.Error("the same password has the same hash, or is in it")
	}
	before := bytes.Clone(a)
	if !isPassword(a, "correct horse") || isPassword(a, "correct horsf") || isPassword(a, "") || isPassword(nil, "") || isPassword(nobody, "") {
		t.Error("compared wrongly")
	}
	if !bytes.Equal(a, before) {
		t.Error("comparing changed it")
	}
	for _, p := range []string{"", "seven c", strings.Repeat("x", maxPassword+1)} {
		if _, err := HashPassword(p); CodeOf(err) != Invalid {
			t.Errorf("%d characters: %v", len(p), err)
		}
	}
}
