package chunkd

import (
	"errors"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Counts are of what this server did since it was started.
func (s *Server) Counts() *meta.Traffic {
	return &meta.Traffic{Read: s.read.Load(), Reads: s.reads.Load(), Written: s.written.Load(), Writes: s.writes.Load(), Copied: s.copied.Load(), Copies: s.copiesHad.Load()}
}

// Well says why this chunk server is of no use now, nil if it is.
func (s *Server) Well() error {
	some := false
	for _, d := range s.disks {
		d.mu.RLock()
		some = some || d.st != nil
		d.mu.RUnlock()
	}
	if !some {
		return errors.New("no disk works")
	}
	if at := s.heard.Load(); at == 0 || time.Since(time.Unix(0, at)) > 15*time.Second {
		return errors.New("no active master answers")
	}
	return nil
}
