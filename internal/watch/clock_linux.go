package watch

import (
	"time"

	"golang.org/x/sys/unix"
)

// Now is a clock that only goes forward, also while the machine sleeps.
func Now() time.Duration {
	var t unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &t) != nil {
		panic("no clock")
	}
	return time.Duration(t.Nano())
}
