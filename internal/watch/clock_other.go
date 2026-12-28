//go:build !linux

package watch

import "time"

var begun = time.Now()

// Now is a clock that only goes forward.
func Now() time.Duration { return time.Since(begun) + time.Hour }
