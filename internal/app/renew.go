package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/paularlott/sennitfs/internal/wire"
)

// A part with a key of its own takes the certificates of a new cluster key by
// itself, and writes them to its key file: see "Another cluster key" in
// docs/design.md.

// renewEvery is how often a process that runs asks whether there is another
// cluster key.
const renewEvery = time.Minute

// KeepKey does so until ctx ends.
func (c *Config) KeepKey(ctx context.Context, r *wire.Remote, log *slog.Logger) {
	if c.part == nil || !c.OwnKey() {
		return
	}
	said := ""
	next := time.Now()
	for {
		if time.Now().After(next) || c.part.Stale() {
			next = time.Now().Add(renewEvery)
			c.part.Settled()
			one, cancel := context.WithTimeout(ctx, 10*time.Second)
			taken, err := c.RenewKey(one, r)
			cancel()
			if taken {
				log.Info("the cluster key was changed, and this part goes on with the new one", "keys", c.part.Known())
			}
			var u *UnsavedKey
			switch {
			case errors.As(err, &u) && err.Error() != said:
				said = err.Error()
				log.Error("this part can't start again once the old cluster key is gone", "error", err)
			case err == nil:
				said = ""
			}
		}
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

// StaleKey says whether a master or chunk server showed another cluster key.
func (c *Config) StaleKey() bool { return c.OwnKey() && c.part != nil && c.part.Stale() }

// UnsavedKey is the error when what a part needs isn't in its key file.
type UnsavedKey struct{ Err error }

func (u *UnsavedKey) Error() string { return "writing the key file: " + u.Err.Error() }
func (u *UnsavedKey) Unwrap() error { return u.Err }

// RenewKey asks once, and says whether there was something new. The masters are
// told in the end that it is in the file, as only then the old key can go.
func (c *Config) RenewKey(ctx context.Context, r *wire.Remote) (taken bool, err error) {
	if c.part == nil || !c.OwnKey() {
		return false, errors.New("this configuration has the cluster key, and no key of a part")
	}
	for range 2 {
		q := c.part.Renewal()
		if err = c.saveKey(); err != nil {
			err = &UnsavedKey{err}
			q.Failed = err.(*UnsavedKey).Err.Error()
		}
		var a wire.Renewed
		if e := r.Ask(ctx, "/master/renew", q, &a); e != nil {
			return taken, errors.Join(err, e)
		}
		ok, e := c.part.Take(&a)
		if e != nil {
			return taken, errors.Join(err, e)
		}
		if !ok {
			break
		}
		taken = true
	}
	return taken, err
}

// saveKey brings the key file up to date, if it isn't.
func (c *Config) saveKey() error {
	path := c.file(c.KeyFile)
	if c.savedKeys == fmt.Sprint(c.part.Known()) {
		return nil
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	has, err := wire.ParsePartKey(old)
	if err != nil {
		return err
	}
	if has.ID != c.part.ID {
		return errors.New("there is another key in " + path + " by now")
	}
	if fmt.Sprint(has.Known()) != fmt.Sprint(c.part.Known()) {
		b := []byte(c.part.Token() + "\n")
		if !wire.IsToken(old) {
			if b, err = c.part.File(); err != nil {
				return err
			}
		}
		if err := Replace(path, b); err != nil {
			return err
		}
	}
	c.savedKeys = fmt.Sprint(c.part.Known())
	return nil
}

// Replace writes a file anew, with the owner and mode it had. It is there whole or
// as it was, but for one that is mounted by itself, as in a container: that can
// only be written over.
func Replace(path string, b []byte) error {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp := path + ".new"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.Write(b)
		if err == nil {
			err = keepOwner(f, fi)
		}
		if err == nil {
			err = f.Chmod(fi.Mode().Perm())
		}
		if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
			err = os.Rename(tmp, path)
		}
		if err == nil {
			return syncDir(filepath.Dir(path))
		}
		os.Remove(tmp)
	}
	f, e := os.OpenFile(path, os.O_WRONLY, 0)
	if e != nil {
		if errors.Is(e, fs.ErrPermission) {
			return e
		}
		return errors.Join(err, e)
	}
	_, e = f.WriteAt(b, 0)
	if e == nil {
		e = f.Truncate(int64(len(b)))
	}
	return errors.Join(e, f.Sync(), f.Close())
}
