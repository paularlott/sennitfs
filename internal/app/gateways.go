package app

import (
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/nfs"
	"github.com/paularlott/sennitfs/internal/s3"
)

// gateways starts the servers for clients of the storage.
func gateways(c *Config, log *slog.Logger, gateway func(kind string, lost func()) *client.Client,
	serve func(what, listen, cert, key string, h http.Handler) error, closers *[]func()) error {
	if x := c.S3; x != nil {
		h := s3.New(gateway("s3", nil), s3.Options{Logger: log, Region: x.Region})
		if err := serve("s3", x.Listen, x.TLSCert, x.TLSKey, h); err != nil {
			return err
		}
	}
	if x := c.NFS; x != nil {
		allow, err := prefixes(x.Allow)
		if err != nil {
			return err
		}
		var srv atomic.Pointer[nfs.Server]
		cl := gateway("nfs", func() {
			if s := srv.Load(); s != nil {
				s.SessionLost()
			}
		})
		s, err := nfs.Start(cl, nfs.Options{Listen: x.Listen, Allow: allow, Logger: log, RootSquash: x.RootSquash, V4Lease: time.Duration(x.V4Lease)})
		if err != nil {
			return err
		}
		srv.Store(s)
		// Stopping comes before the client is closed: it saves what is held.
		*closers = append(*closers, func() {
			if err := s.Close(); err != nil {
				log.Error("not everything written over NFS could be saved; clients will send it again", "error", err)
			}
		})
		log.Info("nfs is ready", "addr", s.Addr().String())
	}
	return nil
}
