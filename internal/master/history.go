package master

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/mlog"
)

// The file "history" names the one that this master's data belongs to, if that
// isn't the cluster's first, and where it began if that was here.

func readHistory(dir string) (id string, founded mlog.Position, err error) {
	b, err := os.ReadFile(filepath.Join(dir, "history"))
	if errors.Is(err, os.ErrNotExist) {
		return "", founded, nil
	}
	if err != nil {
		return "", founded, err
	}
	if _, err := fmt.Sscan(string(b), &id, &founded.Epoch, &founded.Index); err != nil {
		return "", founded, fmt.Errorf("%s is damaged: %w", filepath.Join(dir, "history"), err)
	}
	return id, founded, nil
}

func writeHistory(dir, id string, founded mlog.Position) error {
	if id == "" {
		return nil
	}
	path := filepath.Join(dir, "history")
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, id, founded.Epoch, founded.Index)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	return meta.SyncDir(dir)
}
