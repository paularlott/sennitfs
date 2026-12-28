package nfs

import "log/slog"

// MountOptions say what to mount where on this machine.
type MountOptions struct {
	At string // an existing folder
	// Path is a bucket, or a folder in one; empty for all buckets.
	Path     string
	Logger   *slog.Logger
	MaxDirty int64 // as in Options
}
