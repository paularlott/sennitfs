// Package nfs serves the cluster's files over NFSv3 and NFSv4.0. Any number of
// servers can serve them at once.
//
// A file handle is the file's number in the cluster, so it is good on every
// server, and for as long as the file is there. Nothing about files is kept
// here but data written and not yet saved, which the client has to keep as
// well until it is told otherwise (COMMIT).
package nfs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/client"
)

type Options struct {
	Listen string // address and port, for NFS and MOUNT
	// Allow lists who may connect, only this machine when empty. They are
	// believed: whoever connects can be any user.
	Allow  []netip.Prefix
	Logger *slog.Logger
	// MaxDirty is how much written data is held at most until it is saved (256 MiB).
	// Requests being handled may hold as much again.
	MaxDirty int64
	// DefaultUID and DefaultGID are who makes a call that doesn't say
	// (AUTH_NONE). Both 0 means nobody, 65534.
	DefaultUID, DefaultGID uint32
	// RootSquash takes root for the default user. Else root is believed.
	RootSquash bool
	// V4Lease is how long an NFSv4 client may be silent (30 s).
	V4Lease time.Duration
}

type Server struct {
	log    *slog.Logger
	ln     net.Listener
	srv    *gonfs.Server
	data   *store
	locks  *locks
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
	err    error
}

// Start serves until Close. The client's OnSessionLost has to call SessionLost.
func Start(c *client.Client, o Options) (*Server, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if len(o.Allow) == 0 {
		o.Allow = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	}
	if o.V4Lease <= 0 {
		o.V4Lease = 30 * time.Second
	}
	if o.MaxDirty <= 0 {
		o.MaxDirty = 256 << 20
	}
	if o.DefaultUID == 0 && o.DefaultGID == 0 {
		o.DefaultUID, o.DefaultGID = 65534, 65534
	}
	ln, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return nil, fmt.Errorf("nfs: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{log: o.Logger, ln: ln, cancel: cancel}
	s.locks = newLocks(ctx, c, o.Logger)
	s.data = newStore(ctx, c, o.Logger, o.MaxDirty, s.locks.held)
	s.locks.flush = s.data.flushFile
	b := &backend{c: c, log: o.Logger, data: s.data}
	s.srv = &gonfs.Server{
		Backend:            b,
		MapCred:            o.caller,
		Context:            ctx,
		ConcurrentHandlers: 128,
		MaxRequestBytes:    o.MaxDirty,
		EnabledNFSVersions: []uint32{3, 4},
		NFSv4Locker:        s.locks,
		NFSv4Lease:         o.V4Lease,
		OnPanic: func(call string, v any, stack []byte) {
			o.Logger.Error("a request failed badly", "call", call, "panic", v, "stack", string(stack))
		},
	}
	s.wg.Go(func() {
		if err := s.srv.Serve(&listener{ln, o.Allow, o.Logger}); !errors.Is(err, gonfs.ErrServerClosed) {
			o.Logger.Error("the NFS server stopped", "error", err)
		}
	})
	s.wg.Go(func() { s.data.run(ctx) })
	s.wg.Go(func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				s.srv.SweepNFSv4State()
				s.locks.again()
			case <-ctx.Done():
				return
			}
		}
	})
	return s, nil
}

func (s *Server) Addr() net.Addr { return s.ln.Addr() }

// Close stops serving and saves what is still held. What can't be saved is
// reported; clients that weren't told it is saved send it to the next server,
// whose write verifier is another.
func (s *Server) Close() error {
	s.once.Do(func() {
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		s.srv.Shutdown(ctx)
		s.err = s.data.flushAll()
		s.cancel()
		s.wg.Wait()
	})
	return s.err
}

// SessionLost is to be called when the client's session ended, and with it
// every lock. NFSv4 clients are told so by the refusal of all their stateids.
// Written data that isn't saved yet is dropped where the file was locked:
// others may have had the lock since. The write verifier changes then, by
// which clients know. It doesn't wait for anything.
func (s *Server) SessionLost() {
	s.log.Warn("the session was lost, and all locks with it")
	was := s.locks.reset()
	s.srv.ExpireNFSv4State()
	s.data.lost(was)
}

// listener lets in only those allowed.
type listener struct {
	net.Listener
	allow []netip.Prefix
	log   *slog.Logger
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		from, err := netip.ParseAddrPort(c.RemoteAddr().String())
		if err == nil {
			a := from.Addr().Unmap().WithZone("")
			for _, p := range l.allow {
				if p.Contains(a) {
					return c, nil
				}
			}
		}
		l.log.Warn("connection refused", "from", c.RemoteAddr())
		c.Close()
	}
}
