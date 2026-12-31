package nfs

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// locks keeps NFSv4's byte range locks in the cluster, where all servers see
// them. go-nfs names a file by its number, in decimal.
type locks struct {
	ctx   context.Context
	c     *client.Client
	log   *slog.Logger
	flush func(ino uint64) error

	mu sync.Mutex
	// mine is a copy of the locks held through this server, to know which
	// files are locked.
	mine gonfs.ByteRangeLocker
	// clients that asked for a lock, and so may have some.
	clients map[string]bool
	// pending are releases that failed. True is for all of the client's.
	pending map[gonfs.LockOwner]bool
	// releasing is held to release for one owner late, and shared to lock.
	releasing sync.RWMutex
}

var (
	_ gonfs.ByteRangeLocker = (*locks)(nil)
	_ gonfs.LockPaths       = (*locks)(nil)
	_ gonfs.LockHolder      = (*locks)(nil)
)

func newLocks(ctx context.Context, c *client.Client, log *slog.Logger) *locks {
	l := &locks{ctx: ctx, c: c, log: log, pending: map[gonfs.LockOwner]bool{}}
	l.reset()
	return l
}

func unlimited() gonfs.ByteRangeLocker { return gonfs.NewMemoryLocker(math.MaxInt/2, math.MaxInt/2) }

func name(ino uint64) string { return strconv.FormatUint(ino, 10) }

// Rename and Remove have nothing to do: locks are on the file, not its name.
func (l *locks) Rename(from, to string) {}
func (l *locks) Remove(path string)     {}

func anyLock(m gonfs.ByteRangeLocker, ino uint64) bool {
	c, _ := m.Test(gonfs.LockOwner{}, name(ino), gonfs.LockRange{End: math.MaxUint64, Exclusive: true})
	return c != nil
}

// held says whether anybody has a lock on a file through this server.
func (l *locks) held(ino uint64) bool {
	l.mu.Lock()
	m := l.mine
	l.mu.Unlock()
	return anyLock(m, ino)
}

// Holds says whether an owner has a lock on a file through this server.
func (l *locks) Holds(o gonfs.LockOwner, path string) bool {
	l.mu.Lock()
	m := l.mine
	l.mu.Unlock()
	return m.(gonfs.LockHolder).Holds(o, path)
}

// reset forgets all locks, and returns a way to ask about those there were.
func (l *locks) reset() func(ino uint64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	was := l.mine
	l.mine, l.clients = unlimited(), map[string]bool{}
	clear(l.pending)
	return func(ino uint64) bool { return was != nil && anyLock(was, ino) }
}

func (l *locks) asked(client string) {
	l.mu.Lock()
	l.clients[client] = true
	l.mu.Unlock()
}

func lockOf(o gonfs.LockOwner, r gonfs.LockRange) meta.Lock {
	return meta.Lock{Client: o.Client, Owner: o.Owner, Start: r.Start, End: r.End, Exclusive: r.Exclusive}
}

func conflictOf(k *meta.Lock) *gonfs.LockConflict {
	return &gonfs.LockConflict{LockRange: gonfs.LockRange{Start: k.Start, End: k.End, Exclusive: k.Exclusive},
		Owner: gonfs.LockOwner{Client: k.Client, Owner: k.Owner}}
}

func (l *locks) Lock(o gonfs.LockOwner, path string, r gonfs.LockRange) (*gonfs.LockConflict, error) {
	_, c, err := l.lock(o, path, r)
	return c, err
}

// lock is Lock, and says whether the lock was given here: see client.Lock.
func (l *locks) lock(o gonfs.LockOwner, path string, r gonfs.LockRange) (here bool, _ *gonfs.LockConflict, _ error) {
	ino, err := strconv.ParseUint(path, 10, 64)
	if err != nil {
		return false, nil, err
	}
	l.releasing.RLock()
	defer l.releasing.RUnlock()
	l.asked(o.Client)
	l.mu.Lock()
	delete(l.pending, o) // it would drop the new lock as well
	l.mu.Unlock()

	here, err = l.c.TakeLock(l.ctx, ino, lockOf(o, r))
	l.asked(o.Client) // the session may have been lost meanwhile
	var e *meta.Error
	if errors.As(err, &e) {
		switch e.Code {
		case meta.Locked:
			if e.Lock != nil {
				return here, conflictOf(e.Lock), nil
			}
		case meta.TooBig:
			return here, nil, gonfs.ErrLockLimit
		}
	}
	if err != nil {
		return here, nil, status(err, true)
	}
	l.mu.Lock()
	m := l.mine
	l.mu.Unlock()
	_, err = m.Lock(o, path, r)
	return here, nil, err
}

// Unlock saves what was written under the lock before anybody else can have it.
func (l *locks) Unlock(o gonfs.LockOwner, path string, r gonfs.LockRange) error {
	ino, err := strconv.ParseUint(path, 10, 64)
	if err != nil {
		return err
	}
	if err := l.flush(ino); err != nil && codeOf(err) != gonfs.NFSStatusStale {
		return err
	}
	l.mu.Lock()
	m := l.mine
	l.mu.Unlock()
	// First here: once the cluster has it back another can take it at once, and is
	// not to find it here still.
	if err := m.Unlock(o, path, r); err != nil {
		return err
	}
	if err := l.c.Unlock(l.ctx, ino, lockOf(o, r)); err != nil {
		m.Lock(o, path, r)
		return status(err, true)
	}
	return nil
}

func (l *locks) Test(o gonfs.LockOwner, path string, r gonfs.LockRange) (*gonfs.LockConflict, error) {
	ino, err := strconv.ParseUint(path, 10, 64)
	if err != nil {
		return nil, err
	}
	k, err := l.c.TestLock(l.ctx, ino, lockOf(o, r))
	if err != nil {
		return nil, status(err, true)
	}
	if k == nil {
		return nil, nil
	}
	return conflictOf(k), nil
}

func (l *locks) ReleaseOwner(o gonfs.LockOwner) {
	l.mu.Lock()
	l.mine.ReleaseOwner(o)
	asked := l.clients[o.Client]
	l.mu.Unlock()
	if asked {
		l.release(o, false)
	}
}

// ReleaseClient doesn't wait: go-nfs calls it holding a mutex. The client's
// name is never used again.
func (l *locks) ReleaseClient(client string) {
	l.mu.Lock()
	l.mine.ReleaseClient(client)
	asked := l.clients[client]
	delete(l.clients, client)
	l.mu.Unlock()
	if asked {
		go l.release(gonfs.LockOwner{Client: client}, true)
	}
}

func (l *locks) release(o gonfs.LockOwner, all bool) {
	err := l.c.UnlockAll(l.ctx, &meta.DropLocks{Client: o.Client, Owner: o.Owner, All: all})
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		delete(l.pending, o)
		return
	}
	l.log.Warn("locks couldn't be released yet", "error", err)
	l.pending[o] = all
}

// again releases what couldn't be before.
func (l *locks) again() {
	l.mu.Lock()
	var todo []gonfs.LockOwner
	for o := range l.pending {
		todo = append(todo, o)
	}
	l.mu.Unlock()
	for _, o := range todo {
		func() {
			l.releasing.Lock()
			defer l.releasing.Unlock()
			l.mu.Lock()
			all, still := l.pending[o]
			l.mu.Unlock()
			if still {
				ctx, stop := context.WithTimeout(l.ctx, 2*time.Second)
				defer stop()
				if l.c.UnlockAll(ctx, &meta.DropLocks{Client: o.Client, Owner: o.Owner, All: all}) == nil {
					l.mu.Lock()
					delete(l.pending, o)
					l.mu.Unlock()
				}
			}
		}()
	}
}
