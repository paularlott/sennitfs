package app

import (
	"log/slog"
	"net"
	"testing"
	"time"
)

func TestWhenThere(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	served := make(chan net.Listener, 1)
	serve := func(l net.Listener) func() { served <- l; return func() { l.Close() } }

	stop, err := whenThere("127.0.0.1:0", log, serve)
	if err != nil {
		t.Fatal(err)
	}
	l := <-served
	// An address that another program uses is an error, as waiting wouldn't help.
	if _, err := whenThere(l.Addr().String(), log, serve); err == nil {
		t.Fatal("an address in use was accepted")
	}
	stop()
	if _, err := net.Dial("tcp", l.Addr().String()); err == nil {
		t.Fatal("still open after the end")
	}

	// One that this machine doesn't have (it is for documentation) doesn't stop it.
	stop, err = whenThere("192.0.2.1:7700", log, serve)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	stop()
	if len(served) != 0 {
		t.Fatal("served at an address that isn't there")
	}
}
