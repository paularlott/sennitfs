//go:build !linux

package nfs

import (
	"context"
	"errors"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

func newMount(c *client.Client, o MountOptions, ready func(*Mount)) (*Mount, error) {
	return nil, errors.New("mounting works on Linux only; elsewhere mount an NFS server")
}

type Mount struct{}

func (m *Mount) Wait()                                              {}
func (m *Mount) Close() error                                       { return nil }
func (m *Mount) SessionLost()                                       {}
func (m *Mount) Touched(kind meta.KeyKind, ino uint64, name string) {}
func (m *Mount) Settle(ctx context.Context, ino uint64) error       { return nil }
func (m *Mount) BeforeGive(ctx context.Context, ino uint64) error   { return nil }
func (m *Mount) Sealed(ino, at uint64)                              {}
func (m *Mount) Stale([]client.Known)                               {}
func (m *Mount) Forgot()                                            {}
