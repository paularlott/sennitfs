package chunkstore

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// What a store's directory holds.
const (
	lockName  = "LOCK"
	idName    = "ID" // "<uuid> <layout>"
	indexName = "index"
	packsName = "packs"
	// What ID has behind the id. "packs" is from before chunks could be
	// compressed, and becomes this when it is opened.
	layoutName = "packs2"
	layoutOld  = "packs"
)

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// lockDir takes the directory for this process. The kernel lets go of it when
// the process ends, however it ends.
func lockDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, dir)
		}
		return nil, fmt.Errorf("chunkstore: locking %s: %w", dir, err)
	}
	return f, nil
}

// diskID returns the directory's id, giving it one if it is new.
func diskID(dir string) (id string, err error) {
	path := filepath.Join(dir, idName)
	b, err := os.ReadFile(path)
	if err == nil {
		id, k, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
		if !uuidRE.MatchString(id) {
			return "", fmt.Errorf("chunkstore: %s is damaged", path)
		}
		if k != layoutName && k != layoutOld {
			return "", fmt.Errorf("chunkstore: %s holds a store of kind %q, which this version can't read", dir, k)
		}
		if k == layoutOld {
			return id, writeID(dir, id, layoutName)
		}
		return id, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	// The id is written before anything else, so data without one means that it
	// was lost. A new id would make these chunks another disk's.
	for _, name := range []string{indexName, packsName} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return "", err
			}
			return "", fmt.Errorf("chunkstore: %s has data but its %s file is missing", dir, idName)
		}
	}

	var u [16]byte
	rand.Read(u[:])
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	id = fmt.Sprintf("%x-%x-%x-%x-%x", u[:4], u[4:6], u[6:8], u[8:10], u[10:])
	return id, writeID(dir, id, layoutName)
}

func writeID(dir, id, layout string) error {
	path := filepath.Join(dir, idName)
	if err := writeFile(path+".new", path, []byte(id+" "+layout+"\n"), true); err != nil {
		return err
	}
	return syncDir(dir)
}

// writeFile writes tmp and renames it to path. The caller syncs the directory.
func writeFile(tmp, path string, data []byte, sync bool) error {
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && sync {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func diskSpace(dir string) (total, free uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, fmt.Errorf("chunkstore: statfs %s: %w", dir, err)
	}
	return uint64(st.Blocks) * uint64(st.Bsize), uint64(st.Bavail) * uint64(st.Bsize), nil
}
