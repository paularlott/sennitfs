package chunkstore

import (
	"os"

	"golang.org/x/sys/unix"
)

// syncDisk writes everything on dir's filesystem to the disk, what was written
// through memory maps included.
func syncDisk(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return os.NewSyscallError("syncfs", unix.Syncfs(int(f.Fd())))
}
