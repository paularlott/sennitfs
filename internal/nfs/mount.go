package nfs

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"sync/atomic"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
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
	// Journals has files that are changed in small steps, each made safe, have a
	// journal for that: see docs/journals.md.
	Journals bool
	// other makes a client of its own for Clone, for which what this mount holds
	// is another's.
	other func() *client.Client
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
	x := client.Config{Cluster: c.Cluster, Kind: "clone", Logger: c.Logger}
	o.other = func() *client.Client {
		y := x
		y.Gateway = c.Gateway + ":clone:" + rand.Text() // the same again would end the one before
		return client.New(y)
	}
	c.OnSessionLost = func() { with((*Mount).SessionLost) }
	c.OnTouched = func(k meta.KeyKind, ino uint64, name string) { with(func(m *Mount) { m.Touched(k, ino, name) }) }
	c.OnForgot = func() { with((*Mount).Forgot) }
	c.OnStale = func(l []client.Known) { with(func(m *Mount) { m.Stale(l) }) }
	c.OnSealed = func(ino, at uint64) { with(func(m *Mount) { m.Sealed(ino, at) }) }
	c.BeforeGive = func(ctx context.Context, ino uint64) error {
		if m := p.Load(); m != nil {
			return m.BeforeGive(ctx, ino)
		}
		return nil
	}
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
