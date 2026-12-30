package meta

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	CheckRecent = true
	os.Exit(m.Run())
}
