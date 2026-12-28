package logstore

import (
	"os"

	"golang.org/x/sys/unix"
)

// flush makes what was written to a file durable, its length included.
func flush(f *os.File) error {
	for {
		if err := unix.Fdatasync(int(f.Fd())); err != unix.EINTR {
			return err
		}
	}
}

func bootSession() (string, error) { return "", nil }
