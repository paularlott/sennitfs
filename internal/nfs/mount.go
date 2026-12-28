package nfs

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

// MountOptions say what to mount where on this machine.
type MountOptions struct {
	At string // an existing folder
	// Path is a bucket, or a folder in one; empty for all buckets.
	Path     string
	Logger   *slog.Logger
	MaxDirty int64 // as in Options
	// Sync has making and closing a new file always wait for the cluster.
	Sync bool
}

// StartMount mounts with a client made from c, which is to be closed after the
// mount.
func StartMount(c client.Config, o MountOptions) (*Mount, *client.Client, error) {
	var p atomic.Pointer[Mount]
	with := func(fn func(*Mount)) {
		if m := p.Load(); m != nil {
			fn(m)
		}
	}
	c.OnSessionLost = func() { with((*Mount).SessionLost) }
	c.OnTouched = func(k meta.KeyKind, ino uint64, name string) { with(func(m *Mount) { m.Touched(k, ino, name) }) }
	c.OnForgot = func() { with((*Mount).Forgot) }
	if !o.Sync {
		c.Settle = func(ctx context.Context, ino uint64) error {
			if m := p.Load(); m != nil {
				return m.Settle(ctx, ino)
			}
			return errors.New("not mounted yet")
		}
	}
	cl := client.New(c)
	m, err := newMount(cl, o, func(m *Mount) { p.Store(m) })
	if err != nil {
		cl.Close()
		return nil, nil, err
	}
	return m, cl, nil
}
