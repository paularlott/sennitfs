package wire

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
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
	Caller *Caller
	dir    *Directory

	mu  sync.Mutex
	cur Peer // the one to ask

	bad chan Bad
}

// refreshEvery is how often a process that runs asks who the masters are, when
// nothing makes it do so before. If all it knows are lost sooner after others
// were added than this, it doesn't find those.
const refreshEvery = 5 * time.Second

func NewRemote(c *Caller, dir *Directory) *Remote {
	r := &Remote{Caller: c, dir: dir, bad: make(chan Bad, 64)}
	go func() {
		t := time.NewTicker(refreshEvery)
		defer t.Stop()
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			select {
			case <-t.C:
				if dir != nil { // one that only moves chunks has none
					dir.Refresh(ctx)
				}
			case b := <-r.bad:
				r.Ask(ctx, "/master/bad", &b, nil)
			}
			cancel()
		}
	}()
	return r
}

func (r *Remote) master() (Peer, *Caller) {
	l, c := r.dir.Masters()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(l, r.cur) {
		r.cur = l[0]
	}
	return r.cur, r.Caller.like(c)
}

// Reach waits until a master answers, whatever it says. It returns an error when
// ctx ends, or when one is of a version this one doesn't work with. waiting is
// called when it has to wait.
func (r *Remote) Reach(ctx context.Context, waiting func(error)) error {
	for told := false; ; {
		var last error
		masters, _ := r.dir.Masters()
		for _, m := range masters {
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
		r.dir.Refresh(ctx)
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
func (r *Remote) failed(ctx context.Context, err error, at Peer) {
	if errors.Is(err, context.Canceled) {
		return // by who asked: that says nothing about the master
	}
	name := ""
	var e *meta.Error
	if errors.As(err, &e) {
		switch e.Code {
		case meta.NotActive:
			name = e.Text
		case meta.Unavailable:
		default:
			return // an answer
		}
	}
	masters, _ := r.dir.Masters()
	named := func(m Peer) bool { return m.ID == name }
	if name != "" && !slices.ContainsFunc(masters, named) {
		r.dir.Refresh(ctx) // it was added
		masters, _ = r.dir.Masters()
	} else if name == "" {
		go r.dir.Refresh(context.Background())
	}
	next := slices.IndexFunc(masters, named)
	if next < 0 || masters[next] == at {
		next = (slices.Index(masters, at) + 1) % len(masters)
	}
	r.mu.Lock()
	if r.cur == at {
		r.cur = masters[next]
	}
	r.mu.Unlock()
}

// Ask makes one attempt at a request to the active master.
func (r *Remote) Ask(ctx context.Context, path string, in, out any) error {
	m, c := r.master()
	err := c.Call(ctx, m.Addr, path, in, out)
	if err != nil {
		r.failed(ctx, err, m)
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
func (r *Remote) PutChunk(ctx context.Context, to meta.Address, h meta.Hash, data, packed []byte) (rc meta.Receipt, err error) {
	if packed != nil {
		data = packed
	}
	b, err := r.Caller.Bytes(ctx, http.MethodPut, to.Addr, putPath("/chunk/", to, nil, h, packed != nil), data)
	if err != nil {
		return rc, err
	}
	if err := meta.Decode(b, &rc); err != nil {
		return rc, err
	}
	return rc, rightReceipt(&rc, to, h)
}

// PassChunk is PutChunk for several chunk servers. It is sent to the first, which
// stores it and passes it on to the next meanwhile. The receipts are of those that
// have it: with an error they aren't all there.
func (r *Remote) PassChunk(ctx context.Context, to []meta.Address, h meta.Hash, data, packed []byte) ([]meta.Receipt, error) {
	if packed != nil {
		data = packed
	}
	return r.pass(ctx, "/chunk/", to, h, data, packed != nil)
}

// PassOn is what a chunk server does with it then. data may be compressed.
func (r *Remote) PassOn(ctx context.Context, to []meta.Address, h meta.Hash, data []byte, packed bool) ([]meta.Receipt, error) {
	return r.pass(ctx, "/passed/", to, h, data, packed)
}

func (r *Remote) pass(ctx context.Context, path string, to []meta.Address, h meta.Hash, data []byte, packed bool) ([]meta.Receipt, error) {
	b, err := r.Caller.Bytes(ctx, http.MethodPut, to[0].Addr, putPath(path, to[0], to[1:], h, packed), data)
	if err != nil {
		return nil, err
	}
	var p Passed
	if len(to) == 1 {
		p.Receipts = make([]meta.Receipt, 1)
		err = meta.Decode(b, &p.Receipts[0])
	} else {
		err = meta.Decode(b, &p)
	}
	if err != nil {
		return nil, err
	}
	if len(p.Receipts) > len(to) {
		return nil, errors.New("more receipts than chunk servers")
	}
	for n := range p.Receipts {
		if err := rightReceipt(&p.Receipts[n], to[n], h); err != nil {
			return p.Receipts[:n], err
		}
	}
	if len(p.Receipts) < len(to) {
		return p.Receipts, fmt.Errorf("%s couldn't pass it on: %s", to[len(p.Receipts)-1].ID, p.Why)
	}
	return p.Receipts, nil
}

// Passed answers for a chunk that was to be passed on: a receipt of each chunk
// server up to where it got, and why it got no further.
type Passed struct {
	Receipts []meta.Receipt `msgpack:"r"`
	Why      string         `msgpack:"w,omitempty"`
}

func putPath(path string, to meta.Address, then []meta.Address, h meta.Hash, packed bool) string {
	path += h.String()
	if packed {
		path += "/packed"
	}
	q := url.Values{}
	if to.Disk != "" {
		q.Set("disk", to.Disk)
	}
	if len(then) > 0 {
		q.Set("then", base64.RawURLEncoding.EncodeToString(meta.Encode(then)))
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

// Then returns whom a chunk is to be passed on to.
func Then(r *http.Request) (l []meta.Address, err error) {
	s := r.URL.Query().Get("then")
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = meta.Decode(b, &l)
	}
	if err != nil || len(l) > 16 {
		return nil, &meta.Error{Code: meta.Invalid, Text: "then"}
	}
	return l, nil
}

func rightReceipt(rc *meta.Receipt, to meta.Address, h meta.Hash) error {
	if rc.Copy.Server != to.ID || rc.Hash != h {
		return fmt.Errorf("%s is chunk server %q, not %q", to.Addr, rc.Copy.Server, to.ID)
	}
	return nil
}

func (r *Remote) GetChunk(ctx context.Context, from meta.Address, h meta.Hash) ([]byte, error) {
	data, _, err := FetchChunk(ctx, r.Caller, from.Addr, h)
	return data, err
}

// GetPart gets the blocks of a chunk that n bytes from off on are in, checked.
// They come as they are, never compressed, followed by their checksums and the
// size of the whole chunk, 4 bytes each.
func (r *Remote) GetPart(ctx context.Context, from meta.Address, h meta.Hash, off, n int) (*chunkstore.Part, error) {
	b, err := r.Caller.Bytes(ctx, http.MethodGet, from.Addr, fmt.Sprintf("/chunk/%s/part/%d/%d", h, off, n), nil)
	if err != nil {
		return nil, err
	}
	if len(b) < 4 {
		return nil, chunkstore.ErrCorrupt
	}
	p := &chunkstore.Part{Size: int(binary.BigEndian.Uint32(b[len(b)-4:]))}
	b = b[:len(b)-4]
	first, end := chunkstore.Blocks(off, n, p.Size)
	k := (end - first + chunkstore.BlockSize - 1) / chunkstore.BlockSize
	if end <= first || len(b) != end-first+4*k {
		return nil, chunkstore.ErrCorrupt
	}
	p.Off, p.Data = first, b[:end-first:end-first]
	for b = b[end-first:]; len(b) > 0; b = b[4:] {
		p.Sums = append(p.Sums, binary.BigEndian.Uint32(b))
	}
	if !p.Good(h) {
		return nil, chunkstore.ErrCorrupt
	}
	return p, nil
}

// AnswerPart answers what GetPart asks.
func AnswerPart(w http.ResponseWriter, p *chunkstore.Part) {
	b := make([]byte, 0, len(p.Data)+4*len(p.Sums)+4)
	b = append(b, p.Data...)
	for _, s := range p.Sums {
		b = binary.BigEndian.AppendUint32(b, s)
	}
	Answer(w, binary.BigEndian.AppendUint32(b, uint32(p.Size)))
}

// Copying is a header of requests by a chunk server for a chunk it is to have a
// copy of, so that they aren't counted as reads.
const Copying = "SennitFS-Copying"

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

func (r *Remote) AddJournal(ctx context.Context, to meta.Address, id meta.JournalID, n, upto uint64, body []byte) error {
	_, err := r.Caller.Bytes(ctx, http.MethodPut, to.Addr, fmt.Sprintf("/chunk/journal/%s/%d/%d", id, n, upto), body)
	return err
}

func (r *Remote) ReportBad(h meta.Hash, c meta.Copy) {
	select {
	case r.bad <- Bad{h, c}:
	default: // scrubbing finds it too
	}
}
