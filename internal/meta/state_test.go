package meta

import (
	"os"
	"path/filepath"
	"testing"
)

// A process killed at the wrong moment leaves empty files, which Badger
// refuses to open.
func TestOpenAfterKill(t *testing.T) {
	dir := t.TempDir()
	for range 2 {
		s, err := Open(dir, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		for _, n := range []string{"000007.mem", "000007.vlog"} {
			if err := os.WriteFile(filepath.Join(dir, "state-1", n), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
