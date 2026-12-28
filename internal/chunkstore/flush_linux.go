package chunkstore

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

// startWriting has the system begin to write a file out, without waiting.
func startWriting(f *os.File, from, n int64) {
	unix.SyncFileRange(int(f.Fd()), from, n, unix.SYNC_FILE_RANGE_WRITE)
}
