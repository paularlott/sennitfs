//go:build unix

package app

import (
	"io/fs"
	"os"
	"syscall"

	"github.com/paularlott/sennitfs/internal/meta"
)

// keepOwner gives a new file the owner and group of the one it replaces.
func keepOwner(f *os.File, was fs.FileInfo) error {
	now, err := f.Stat()
	if err != nil {
		return err
	}
	a, ok := was.Sys().(*syscall.Stat_t)
	b, ok2 := now.Sys().(*syscall.Stat_t)
	if !ok || !ok2 || a.Uid == b.Uid && a.Gid == b.Gid {
		return nil
	}
	return f.Chown(int(a.Uid), int(a.Gid))
}

func syncDir(dir string) error { return meta.SyncDir(dir) }
