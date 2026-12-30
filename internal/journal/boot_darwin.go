package journal

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func bootTime() string {
	t, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return ""
	}
	return fmt.Sprint(t.Sec, ".", t.Usec)
}
