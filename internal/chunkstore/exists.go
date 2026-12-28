package chunkstore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Exists says whether a store was made in a directory before.
func Exists(dir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, idName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
