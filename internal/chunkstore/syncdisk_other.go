//go:build !linux

package chunkstore

import "golang.org/x/sys/unix"

// syncDisk is only good for development here: sync(2) may return before the
// writing is done, and there is no call for one filesystem that waits.
func syncDisk(string) error {
	unix.Sync()
	return nil
}
