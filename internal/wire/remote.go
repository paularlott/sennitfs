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
	"github.com/paularlott/sennit/internal/version"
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

// Reach waits until a master answers, whatever it says. It returns an error when
// ctx ends, or when one is of a version this one doesn't work with. waiting is
// called when it has to wait.
func (r *Remote) Reach(ctx context.Context, waiting func(error)) error {
	for told := false; ; {
		var last error
		for _, m := range r.masters {
			one, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := r.Caller.Bytes(one, http.MethodGet, m.Addr, "/", nil)
			cancel()
			if err == nil || Answered(err) {
				return nil
			}
			if last = fmt.Errorf("master %s: %w", m.ID, err); errors.Is(err, version.ErrOther) {
				return last
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !told {
			told = true
			waiting(last)
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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

// PutChunk stores data, which can come with what chunkstore.Pack made of it.
func (r *Remote) PutChunk(ctx context.Context, to meta.Address, h meta.Hash, data, packed []byte) (cp meta.Copy, err error) {
	path := "/chunk/" + h.String()
	if packed != nil {
		path, data = path+"/packed", packed
	}
	b, err := r.Caller.Bytes(ctx, http.MethodPut, to.Addr, path, data)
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
	data, _, err := FetchChunk(ctx, r.Caller, from.Addr, h)
	return data, err
}

// Copying is a header of requests by a chunk server for a chunk it is to have a
// copy of, so that they aren't counted as reads.
const Copying = "Sennit-Copying"

// FetchChunk gets a chunk and checks it. If the other side has it compressed,
// it comes like that, and packed is what came.
func FetchChunk(ctx context.Context, c *Caller, addr string, h meta.Hash) (data, packed []byte, err error) {
	b, err := c.Bytes(ctx, http.MethodGet, addr, "/chunk/"+h.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	if len(b) == 0 {
		return nil, nil, chunkstore.ErrCorrupt
	}
	if data = b[:len(b)-1]; b[len(b)-1] == 1 { // see AnswerChunk
		packed = data
		if data, err = chunkstore.Unpack(packed); err != nil {
			return nil, nil, err
		}
	}
	if chunkstore.Sum(data) != h {
		return nil, nil, chunkstore.ErrCorrupt
	}
	return data, packed, nil
}

// AnswerChunk answers a request for a chunk as it is stored, with a last byte
// that says whether that is compressed.
func AnswerChunk(w http.ResponseWriter, b []byte, packed bool) {
	last := byte(0)
	if packed {
		last = 1
	}
	Answer(w, append(b, last))
}

func (r *Remote) ReportBad(h meta.Hash, c meta.Copy) {
	select {
	case r.bad <- Bad{h, c}:
	default: // scrubbing finds it too
	}
}
