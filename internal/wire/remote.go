package wire

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
)

// Peer is a master as configured.
type Peer struct{ ID, Addr string }

// Bad is a report of a copy that couldn't be read.
type Bad struct {
	Hash meta.Hash
	Copy meta.Copy
}

// Remote reaches the cluster over the network. It implements client.Cluster.
type Remote struct {
	Caller  *Caller
	masters []Peer

	mu  sync.Mutex
	cur int // the one to ask

	bad chan Bad
}

func NewRemote(c *Caller, masters []Peer) *Remote {
	r := &Remote{Caller: c, masters: masters, bad: make(chan Bad, 64)}
	go func() {
		for b := range r.bad {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			r.Ask(ctx, "/master/bad", &b, nil)
			cancel()
		}
	}()
	return r
}

func (r *Remote) master() (Peer, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.masters[r.cur], r.cur
}

// Elsewhere does nothing: failed has already moved on, from the master that
// failed. Doing it here, for whichever is current by now, would let requests
// that fail together step past the active master time after time.
func (r *Remote) Elsewhere() {}

// failed chooses another master to ask, if the one that was asked is no good:
// the one it named as active, or the next.
func (r *Remote) failed(err error, at int) {
	if errors.Is(err, context.Canceled) {
		return // by who asked: that says nothing about the master
	}
	next := (at + 1) % len(r.masters)
	var e *meta.Error
	if errors.As(err, &e) {
		switch e.Code {
		case meta.NotActive:
			for i, m := range r.masters {
				if m.ID == e.Text && i != at {
					next = i
				}
			}
		case meta.Unavailable:
		default:
			return // an answer
		}
	}
	r.mu.Lock()
	if r.cur == at {
		r.cur = next
	}
	r.mu.Unlock()
}

// Ask makes one attempt at a request to the active master.
func (r *Remote) Ask(ctx context.Context, path string, in, out any) error {
	m, at := r.master()
	err := r.Caller.Call(ctx, m.Addr, path, in, out)
	if err != nil {
		r.failed(err, at)
	}
	return err
}

func (r *Remote) Command(ctx context.Context, c *meta.Command) (*meta.Reply, error) {
	rep := &meta.Reply{}
	if err := r.Ask(ctx, "/master/command", c, rep); err != nil {
		return nil, err
	}
	return rep, nil
}

func (r *Remote) Query(ctx context.Context, q *meta.Query) (*meta.Answer, error) {
	a := &meta.Answer{}
	if err := r.Ask(ctx, "/master/query", q, a); err != nil {
		return nil, err
	}
	return a, nil
}

func (r *Remote) Watch(ctx context.Context, w *meta.Watch) (*meta.Watched, error) {
	a := &meta.Watched{}
	if err := r.Ask(ctx, "/master/watch", w, a); err != nil {
		return nil, err
	}
	return a, nil
}

func (r *Remote) PutChunk(ctx context.Context, to meta.Address, h meta.Hash, data []byte) (cp meta.Copy, err error) {
	b, err := r.Caller.Bytes(ctx, http.MethodPut, to.Addr, "/chunk/"+h.String(), data)
	if err != nil {
		return cp, err
	}
	if err := meta.Decode(b, &cp); err != nil {
		return cp, err
	}
	if cp.Server != to.ID {
		return cp, fmt.Errorf("%s is chunk server %q, not %q", to.Addr, cp.Server, to.ID)
	}
	return cp, nil
}

func (r *Remote) GetChunk(ctx context.Context, from meta.Address, h meta.Hash) ([]byte, error) {
	return FetchChunk(ctx, r.Caller, from.Addr, h)
}

// FetchChunk gets a chunk and checks it.
// Copying is a header of requests by a chunk server for a chunk it is to have a
// copy of, so that they aren't counted as reads.
const Copying = "Sennit-Copying"

func FetchChunk(ctx context.Context, c *Caller, addr string, h meta.Hash) ([]byte, error) {
	b, err := c.Bytes(ctx, http.MethodGet, addr, "/chunk/"+h.String(), nil)
	if err != nil {
		return nil, err
	}
	if chunkstore.Sum(b) != h {
		return nil, chunkstore.ErrCorrupt
	}
	return b, nil
}

func (r *Remote) ReportBad(h meta.Hash, c meta.Copy) {
	select {
	case r.bad <- Bad{h, c}:
	default: // scrubbing finds it too
	}
}
