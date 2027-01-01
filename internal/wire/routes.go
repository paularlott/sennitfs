package wire

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Routes say which addresses are better reached by another one, on the storage
// network. Everybody is known by the address on the public network, and only the
// connections of a Caller that goes Over these use the other one. While it can't
// be reached they use the public one.
type Routes struct {
	log     *slog.Logger
	changes atomic.Int64 // goes up when an address is to be reached another way

	mu   sync.Mutex
	to   map[string]string // the storage address by the public one
	down map[string]bool   // storage addresses that didn't answer, and are tried again
}

const (
	storageDial  = time.Second     // before the public network is used
	storageAgain = 5 * time.Second // between attempts to go back
)

func NewRoutes(log *slog.Logger) *Routes {
	return &Routes{log: log, to: map[string]string{}, down: map[string]bool{}}
}

// Set gives one address another, or none if storage is "".
func (r *Routes) Set(addr, storage string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if storage == addr {
		storage = ""
	}
	if r.to[addr] == storage {
		return
	}
	if storage == "" {
		delete(r.to, addr)
	} else {
		r.to[addr] = storage
	}
	r.changes.Add(1)
}

// Replace forgets all there were and has these. It keeps the map.
func (r *Routes) Replace(all map[string]string) {
	if all == nil {
		all = map[string]string{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !maps.Equal(r.to, all) {
		r.changes.Add(1)
	}
	r.to = all
}

// changed is another number than before once connections may have to go another way.
func (r *Routes) changed() int64 {
	if r == nil {
		return 0
	}
	return r.changes.Load()
}

// via is the address to connect to now.
func (r *Routes) via(addr string) string {
	if r == nil {
		return addr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.to[addr]; ok && !r.down[s] {
		return s
	}
	return addr
}

// connect dials the storage address if there is one that works, or else the
// public one, and says which it was.
func (r *Routes) connect(ctx context.Context, addr string, dial func(ctx context.Context, addr string) (net.Conn, error)) (net.Conn, string, error) {
	s := r.via(addr)
	if s != addr {
		short, cancel := context.WithTimeout(ctx, storageDial)
		c, err := dial(short, s)
		cancel()
		if err == nil {
			return c, s, nil
		}
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			r.failed(addr, s, err, dial)
		} else if c, e := dial(ctx, addr); e != nil {
			return nil, "", e // it is the server that doesn't run, not the network
		} else {
			r.failed(addr, s, err, dial)
			return c, addr, nil
		}
	}
	c, err := dial(ctx, addr)
	return c, addr, err
}

// failed has the public address used until the storage address answers again.
func (r *Routes) failed(addr, s string, err error, dial func(ctx context.Context, addr string) (net.Conn, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.down[s] {
		return
	}
	r.down[s] = true
	r.changes.Add(1)
	r.log.Warn("can't connect over the storage network, using the public one", "addr", s, "instead", addr, "error", err)
	go func() {
		for {
			time.Sleep(storageAgain)
			r.mu.Lock()
			needed := r.to[addr] == s
			if !needed {
				delete(r.down, s)
				r.changes.Add(1)
			}
			r.mu.Unlock()
			if !needed {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), storageDial)
			c, err := dial(ctx, s)
			cancel()
			if err != nil {
				continue
			}
			c.Close()
			r.mu.Lock()
			delete(r.down, s)
			r.changes.Add(1)
			r.mu.Unlock()
			r.log.Info("the storage network works again", "addr", s)
			return
		}
	}()
}
