package client

import (
	"os"
	"syscall"
)

// removed says whether an open file has no name any more.
func removed(f *os.File) bool {
	i, err := f.Stat()
	if err != nil {
		return true
	}
	s, ok := i.Sys().(*syscall.Stat_t)
	return ok && s.Nlink == 0
}
