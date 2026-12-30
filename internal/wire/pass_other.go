//go:build !linux

package wire

import (
	"context"
	"errors"
	"log/slog"
	"os"
)

func NewPasser(func(string) (*os.File, error), *slog.Logger) *Passer { return newPasser() }

func takeFile(context.Context, string, []byte) (*os.File, error) {
	return nil, errors.ErrUnsupported
}
