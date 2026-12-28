package app

import (
	"fmt"
	"os"
	"syscall"
)

// lock keeps two processes from using the same data.
func lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another process is using %s", path)
	}
	return func() { f.Close() }, nil
}
