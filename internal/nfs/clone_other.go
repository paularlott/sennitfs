//go:build !linux

package nfs

import (
	"context"
	"errors"

	"github.com/paularlott/sennitfs/internal/tree"
)

func Clone(context.Context, string, string, CloneOptions) (*tree.Result, error) {
	return nil, errors.New("this works on Linux only")
}
