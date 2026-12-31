package chunkd

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// The marks of disks are apart, also when their folders have the same name.
func TestScrubMark(t *testing.T) {
	a, b := scrubMark("/s", "/mnt/a/sennit"), scrubMark("/s", "/mnt/b/sennit")
	if a == b || filepath.Dir(a) != "/s" {
		t.Fatal(a, b)
	}
	mark := filepath.Join(t.TempDir(), "mark")
	if h, going := scrubFrom(mark); going || h != ([32]byte{}) {
		t.Fatal("there is no mark, and it goes on", h)
	}
	at := sha256.Sum256([]byte("last"))
	os.WriteFile(mark, []byte(hex.EncodeToString(at[:])), 0600)
	if h, going := scrubFrom(mark); !going || h != at {
		t.Fatal("it doesn't go on where it was", h, going)
	}
	os.WriteFile(mark, nil, 0600)
	if _, going := scrubFrom(mark); going {
		t.Fatal("it goes on though all was read")
	}
}
