package app

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/paularlott/sennit/internal/master"
	"github.com/paularlott/sennit/internal/version"
)

// CanRescue says why this machine can't have a first master made from a copy.
func (c *Config) CanRescue() error {
	if c.Master == nil || c.Data == "" {
		return errors.New("this has to be the configuration of a master")
	}
	dir := filepath.Join(c.Data, "master")
	if has, err := master.HasData(dir); err != nil {
		return err
	} else if has {
		return fmt.Errorf("there is data of a master in %s. Move it away, but don't delete it before all is well", dir)
	}
	return nil
}

// Rescue makes the data of the first master of a new history from a copy of the
// metadata.
func Rescue(c *Config, copy *os.File, log *slog.Logger) error {
	if err := c.CanRescue(); err != nil {
		return err
	}
	if err := os.MkdirAll(c.Data, 0700); err != nil {
		return err
	}
	unlock, err := lock(filepath.Join(c.Data, "lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if err := version.Keep(c.Data); err != nil {
		return err
	}
	return master.Rescue(filepath.Join(c.Data, "master"), copy, c.key, log)
}
