package main

import (
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

func TestUnusedText(t *testing.T) {
	now := time.Unix(1e9, 0)
	for _, x := range []struct {
		left time.Duration
		want string
	}{
		{90 * time.Minute, "in about 1h30m"},
		{26 * time.Hour, "in about 26h"},
		{-time.Second, "soon"},
	} {
		r := meta.RepairStatus{Unused: 1, UnusedNext: now.Add(x.left).UnixNano()}
		if s := unusedText(&r, now); !strings.HasSuffix(s, x.want) {
			t.Error(s)
		}
	}
	if s := unusedText(&meta.RepairStatus{}, now); s != "" {
		t.Error(s)
	}
}
