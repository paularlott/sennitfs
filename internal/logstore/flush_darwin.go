package logstore

import (
	"os"

	"golang.org/x/sys/unix"
)

func flush(f *os.File) error { return f.Sync() }

func bootSession() (string, error) { return unix.Sysctl("kern.bootsessionuuid") }
