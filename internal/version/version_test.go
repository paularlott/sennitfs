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
	for _, x := range []struct {
		a, b string
		want bool
	}{{"0.8.3", "0.8.0", true}, {"0.8.3", "0.9.9", true}, {"0.8.3", "0.7.4", false}, {"0.8.3", "0.10.0", false}, {"0.9.3", "0.8.0", true}, {"0.11.0", "0.9.0", false},
		{"0.5.0", "0.4.0", false}, {"0.5.0", "0.5.2", true}, {"0.4.0", "0.4.2", true}, {"0.9.0", "0.10.0", true}, {"1.6.0", "0.6.0", false}, {"0.6.0", "", false}, {"0.6.0", "0.6", false}, {"0.6.0", "0.6.x", false}} {
		if works(x.a, x.b) != x.want || works(x.b, x.a) != x.want {
			t.Errorf("%q with %q: not %v", x.a, x.b, x.want)
		}
	}
}

func TestKeep(t *testing.T) {
	dir := t.TempDir()
	for _, s := range []struct {
		v  string
		ok bool
	}{{"0.7.4", true}, {"0.8.0", false}, {"0.7.5", true}, {"0.9.0", false}} {
		if err := keep(dir, s.v); (err == nil) != s.ok {
			t.Errorf("%s: %v", s.v, err)
		}
	}
	dir = t.TempDir()
	for _, s := range []struct {
		v  string
		ok bool
	}{{"0.8.0", true}, {"0.8.2", true}, {"0.8.1", true}, {"0.7.4", false}, {"0.10.0", false}, {"0.9.3", true}, {"0.8.2", false}, {"0.10.0", true}, {"0.9.9", false}} {
		if err := keep(dir, s.v); (err == nil) != s.ok {
			t.Errorf("%s: %v", s.v, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte("?"), 0o600); err != nil {
		t.Fatal(err)
	}
	if keep(dir, "0.8.0") == nil {
		t.Error("a damaged one is taken")
	}
}
