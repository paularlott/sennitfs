package meta

import (
	"fmt"
	"sync"
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// Who asks after a chunk server was changed gets its new address, whoever else
// asks at the same time.
func TestAddresses(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	index := uint64(0)
	apply := func(op string, body any) {
		index++
		l, err := s.Apply([]mlog.Entry{{Index: index, Epoch: 1, Data: Encode(NewCommand(op, body))}})
		if err != nil {
			t.Fatal(err)
		}
		if e := l[0].(*Reply).Err; e != nil {
			t.Fatal(e)
		}
	}
	addrs := func() (m map[string]string) {
		if err := s.View(func(v *View) error { m = v.t.addressesOf(); return nil }); err != nil {
			t.Error(err)
		}
		return m
	}
	apply("init", &Init{ChunkSize: 1 << 20})
	if m := addrs(); len(m) != 0 {
		t.Fatal(m)
	}
	over := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-over:
					return
				default:
					addrs()
				}
			}
		})
	}
	for n := range 500 {
		id, addr := fmt.Sprint("node", n%3), fmt.Sprint("10.0.0.1:", n)
		apply("server-put", &PutServer{Server: Server{ID: id, Machine: id, Addr: addr, Disks: []Disk{{ID: fmt.Sprint("6d1b2c1e-5d5c-4c54-9a53-00000000000", n%3)}}}})
		if m := addrs(); m[id] != addr {
			t.Fatalf("%s is at %s, and not at %q", id, addr, m[id])
		}
	}
	close(over)
	wg.Wait()
	apply("server-forget", &ForgetServer{ID: "node1"})
	if m := addrs(); len(m) != 2 || m["node1"] != "" {
		t.Error("one was removed:", m)
	}
}
