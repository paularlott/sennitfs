package command

import (
	"runtime/debug"
	"testing"

	"github.com/paularlott/sennitfs/internal/version"
)

func TestNumber(t *testing.T) {
	rev := debug.BuildSetting{Key: "vcs.revision", Value: "dc7d18f73e84dc7d18f73e84"}
	for want, in := range map[string][]debug.BuildSetting{
		"":                         nil,
		" (dc7d18f)":               {rev, {Key: "vcs.modified", Value: "false"}},
		" (dc7d18f, with changes)": {rev, {Key: "vcs.modified", Value: "true"}},
	} {
		if got := number(in); got != version.Version+want {
			t.Errorf("%v: %q", in, got)
		}
	}
}
