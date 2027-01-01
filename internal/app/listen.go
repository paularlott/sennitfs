package app

import (
	"errors"
	"log/slog"
	"net"
	"syscall"
	"time"
)

// whenThere serves at an address of the storage network. If the machine doesn't
// have the address yet, as can be while it boots, it returns anyway and serves once
// the address is there: until then the others use the public one. The function it
// returns ends all of it.
func whenThere(addr string, log *slog.Logger, serve func(net.Listener) (end func())) (stop func(), err error) {
	l, err := net.Listen("tcp", addr)
	if err == nil {
		return serve(l), nil
	}
	if !errors.Is(err, syscall.EADDRNOTAVAIL) {
		return nil, err
	}
	log.Warn("this machine doesn't have its address on the storage network yet, using the public one until it does", "storage_listen", addr)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for said := ""; ; {
			select {
			case <-quit:
				return
			case <-t.C:
			}
			l, err := net.Listen("tcp", addr)
			if err == nil {
				log.Info("the address on the storage network is there now", "storage_listen", addr)
				end := serve(l)
				<-quit
				end()
				return
			}
			if !errors.Is(err, syscall.EADDRNOTAVAIL) && err.Error() != said {
				said = err.Error()
				log.Error("can't listen on the storage network, trying again", "storage_listen", addr, "error", err)
			}
		}
	}()
	return func() { close(quit); <-done }, nil
}
