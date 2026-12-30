package version

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorks(t *testing.T) {
	if !Works(Version) {
		t.Fatal("not even with itself")
	}
	for other, want := range map[string]bool{"0.1.0": true, "0.1.9": true, "0.2.0": false, "0.0.9": false, "1.1.0": false, "": false, "0.1": false, "0.1.x": false} {
		if works("0.1.3", other) != want {
			t.Errorf("0.1.3 with %q: %v", other, !want)
		}
	}
}

func TestKeep(t *testing.T) {
	dir := t.TempDir()
	for _, s := range []struct {
		v  string
		ok bool
	}{{"0.1.0", true}, {"0.1.2", true}, {"0.1.1", true}, {"0.2.0", true}, {"0.1.2", false}, {"0.10.0", true}, {"0.9.0", false}, {"1.0.0", true}, {"0.11.0", false}} {
		if err := keep(dir, s.v); (err == nil) != s.ok {
			t.Errorf("%s: %v", s.v, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte("?"), 0o600); err != nil {
		t.Fatal(err)
	}
	if keep(dir, "1.0.0") == nil {
		t.Error("a damaged one is taken")
	}
}
