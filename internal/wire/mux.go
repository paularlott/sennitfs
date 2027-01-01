package wire

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Requests whose answers fit in memory don't go over HTTP but share a few
// connections: each is a frame with a number, and the answer has the same
// number. That takes a fraction of the time of an HTTP request. The handlers
// are the same, and a client that asks for HTTP gets it (Caller.Do).
//
// A frame is its length (4 bytes, of what follows), a kind (1), a number (8)
// and the rest. A request has a method (1), the length of the path (2), the
// path, the length of the one header's value (1), the value and the body. An answer
// has a status (2) and the body.
const (
	protoMux  = "sennit/1"
	protoHTTP = "http/1.1"

	frameRequest = 1
	frameAnswer  = 2
	frameCancel  = 3 // the client no longer waits
	framePing    = 4
	framePong    = 5

	frameHead = 13
	maxFrame  = maxReply + 1<<16

	bulky = 32 << 10 // a request or answer this long goes apart from short ones

	// A connection that is silent for pingAfter while an answer is due is asked
	// for a sign of life, and given up after silent.
	pingAfter = 1500 * time.Millisecond
	silent    = 4 * time.Second
)

var methods = []string{http.MethodGet, http.MethodPost, http.MethodPut}

// framed writes frames to a connection, those that come together in one go.
type framed struct {
	net.Conn
	mu      sync.Mutex
	w       *bufio.Writer
	waiting atomic.Int32
	err     error
}

func (f *framed) send(kind byte, id uint64, parts ...[]byte) error {
	n := frameHead - 4
	for _, p := range parts {
		n += len(p)
	}
	var head [frameHead]byte
	binary.BigEndian.PutUint32(head[:], uint32(n))
	head[4] = kind
	binary.BigEndian.PutUint64(head[5:], id)
	f.waiting.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	last := f.waiting.Add(-1) == 0
	if f.err != nil {
		return f.err
	}
	f.w.Write(head[:])
	for _, p := range parts {
		f.w.Write(p)
	}
	// The next one waiting sends this as well.
	if last {
		f.err = f.w.Flush()
	} else {
		_, f.err = f.w.Write(nil)
	}
	if f.err != nil {
		f.Conn.Close()
	}
	return f.err
}

func readFrame(r *bufio.Reader) (kind byte, id uint64, body []byte, err error) {
	var head [frameHead]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		return
	}
	n := binary.BigEndian.Uint32(head[:])
	if n < frameHead-4 || n > maxFrame {
		return 0, 0, nil, fmt.Errorf("frame of %d bytes", n)
	}
	body = make([]byte, n-(frameHead-4))
	_, err = io.ReadFull(r, body)
	return head[4], binary.BigEndian.Uint64(head[5:]), body, err
}

// ---- the side that answers

// answer collects what a handler writes.
type answer struct {
	h      http.Header
	status int
	body   bytes.Buffer
	whole  []byte // the only thing written, not copied if it is large
}

func (a *answer) Header() http.Header { return a.h }
func (a *answer) WriteHeader(s int) {
	if a.status == 0 {
		a.status = s
	}
}
func (a *answer) Write(b []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	if a.whole == nil && a.body.Len() == 0 {
		if len(b) <= 64<<10 {
			b = bytes.Clone(b) // http.Error writes from a buffer that fmt uses again
		}
		a.whole = b
		return len(b), nil
	}
	if a.whole != nil {
		a.body.Write(a.whole)
		a.whole = nil
	}
	return a.body.Write(b)
}

func serveMux(_ *http.Server, conn *tls.Conn, h http.Handler) {
	defer conn.Close()
	conn.SetDeadline(time.Time{})
	f := &framed{Conn: conn, w: bufio.NewWriterSize(conn, 64<<10)}
	cs := conn.ConnectionState()
	all, stop := context.WithCancel(As(context.Background(), peerOf(&cs)))
	defer stop()
	var mu sync.Mutex
	running := map[uint64]context.CancelFunc{} // also those that wait
	var line [lanes]lane
	var ponging atomic.Bool
	r := bufio.NewReaderSize(conn, 64<<10)
	over := make(chan struct{})
	// work answers a request, and then those that wait for its place.
	work := func(l *lane, t *turn) {
		for t != nil {
			t.run()
			mu.Lock()
			if t = nil; len(l.queue) > 0 && all.Err() == nil {
				t, l.queue[0] = l.queue[0], nil
				l.queue = l.queue[1:]
			} else {
				l.n--
			}
			mu.Unlock()
		}
	}
	// Whoever read a request answers it, and has another go on with reading. The
	// other way round each request would wait until another thread has woken up.
	var read func()
	read = func() {
		for {
			kind, id, body, err := readFrame(r)
			if err != nil {
				close(over)
				return
			}
			switch kind {
			case framePing:
				// Not here: the other side may not be reading, and this has to go on.
				// One that is on its way answers all pings until then.
				if ponging.CompareAndSwap(false, true) {
					go func() {
						f.send(framePong, id)
						ponging.Store(false)
					}()
				}
			case frameCancel:
				mu.Lock()
				if c := running[id]; c != nil {
					c()
				}
				mu.Unlock()
			case frameRequest:
				req, err := parseRequest(body)
				if err != nil {
					close(over)
					return
				}
				req.RemoteAddr, req.TLS = conn.RemoteAddr().String(), &cs
				ctx, cancel := context.WithCancel(all)
				size, l := len(body), &line[laneOf(req.URL.Path)]
				t := &turn{size: size, run: func() {
					a := &answer{h: http.Header{}}
					if ctx.Err() != nil { // given up while it waited
						a.WriteHeader(http.StatusServiceUnavailable)
					} else {
						handleOne(h, a, req.WithContext(ctx))
					}
					cancel()
					// Before the answer, as the other side counts until it has that.
					mu.Lock()
					delete(running, id)
					l.bytes -= size
					mu.Unlock()
					b := a.whole
					if b == nil {
						b = a.body.Bytes()
					}
					var st [2]byte
					binary.BigEndian.PutUint16(st[:], uint16(max(a.status, http.StatusOK)))
					f.send(frameAnswer, id, st[:], b)
				}}
				mu.Lock()
				tooMuch := len(l.queue) >= mostWaiting || l.bytes > 0 && l.bytes+size > mostHeld
				now := l.n < mostAtOnce
				if !tooMuch {
					running[id] = cancel
					l.bytes += size
					if now {
						l.n++
					} else {
						l.queue = append(l.queue, t)
					}
				}
				mu.Unlock()
				if tooMuch {
					cancel()
					close(over)
					return
				}
				if now {
					go read()
					work(l, t)
					return
				}
			}
		}
	}
	go read()
	<-over
}

// handleOne runs a handler, and answers for one that panics.
func handleOne(h http.Handler, a *answer, r *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			*a = answer{h: http.Header{}, status: http.StatusInternalServerError, whole: fmt.Appendf(nil, "panic: %v", p)}
		}
	}()
	h.ServeHTTP(a, r)
}

func parseRequest(b []byte) (*http.Request, error) {
	bad := errors.New("damaged request")
	if len(b) < 3 || int(b[0]) >= len(methods) {
		return nil, bad
	}
	method, n := methods[b[0]], int(binary.BigEndian.Uint16(b[1:]))
	if b = b[3:]; len(b) < n+1 {
		return nil, bad
	}
	path, l := string(b[:n]), int(b[n])
	if b = b[n+1:]; len(b) < l {
		return nil, bad
	}
	at, query, _ := strings.Cut(path, "?")
	r := &http.Request{Method: method, URL: &url.URL{Path: at, RawQuery: query}, RequestURI: path, Host: serverName, Header: http.Header{},
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Body: http.NoBody}
	if l > 0 {
		r.Header.Set(headerOf(path), string(b[:l]))
	}
	if b = b[l:]; len(b) > 0 {
		r.Body, r.ContentLength = &whole{b: b}, int64(len(b))
	}
	return r, nil
}

// whole is a body that is in memory already. ReadBody takes it as it is.
type whole struct{ b []byte }

func (w *whole) Read(p []byte) (int, error) {
	if len(w.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, w.b)
	w.b = w.b[n:]
	return n, nil
}
func (w *whole) Close() error { return nil }

// ---- the side that asks

type result struct {
	status int
	body   []byte
	err    error
}

// link is one connection to one address.
type link struct {
	f       *framed
	who     *Identity    // at the other end
	busy    atomic.Int32 // requests with no answer yet
	next    atomic.Uint64
	last    atomic.Int64 // when something came in, by the clock of links
	changes int64        // see pool
	via     string       // the address it was made to: see Routes

	mu      sync.Mutex
	waiting map[uint64]asked
	line    [lanes]lane
	err     error
}

// asked is a request that was sent. When who asked has given up, nobody reads
// what comes to ch.
type asked struct {
	ch   chan result
	lane *lane
	size int
}

var begun = time.Now()

func since() int64 { return int64(time.Since(begun)) }

func (l *link) fail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return
	}
	l.err = err
	l.f.Close()
	for _, a := range l.waiting {
		a.ch <- result{err: err}
	}
	l.waiting = nil
	for i := range l.line {
		for _, t := range l.line[i].queue {
			close(t.ch)
		}
		l.line[i].queue = nil
	}
}

func (l *link) read() {
	r := bufio.NewReaderSize(l.f, 64<<10)
	for {
		kind, id, body, err := readFrame(r)
		if err != nil {
			l.fail(fmt.Errorf("connection to %s: %w", l.f.RemoteAddr(), err))
			return
		}
		l.last.Store(since())
		if kind != frameAnswer || len(body) < 2 {
			continue
		}
		l.mu.Lock()
		a, ok := l.waiting[id]
		if ok {
			delete(l.waiting, id)
			a.lane.give(a.size)
		}
		l.mu.Unlock()
		if ok {
			a.ch <- result{status: int(binary.BigEndian.Uint16(body)), body: body[2:]}
		}
	}
}

var errIdle = errors.New("closed, as it wasn't used")

// unused closes a connection that nobody uses. Taking one and this are both
// done with ls.mu held, so it can't be taken meanwhile.
func (l *link) unused(ls *links, at int) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if l.busy.Load() > 0 || ls.list[at] != l {
		return false
	}
	ls.list[at] = nil
	l.fail(errIdle)
	return true
}

// watch gives up a connection that has gone silent, or wasn't used for idle.
func (l *link) watch(ls *links, at int, idle time.Duration) {
	t := time.NewTicker(pingAfter / 3)
	defer t.Stop()
	var due int64 // since when an answer is due without a sign of life
	for range t.C {
		l.mu.Lock()
		over, waits := l.err != nil, len(l.waiting) > 0
		l.mu.Unlock()
		if over {
			return
		}
		now := since()
		if !waits {
			due = 0
			if now-l.last.Load() > int64(idle) && l.unused(ls, at) {
				return
			}
			continue
		}
		if last := l.last.Load(); due == 0 || last > due {
			due = max(last, now-int64(pingAfter/3))
		}
		switch d := time.Duration(now - due); {
		case d > silent:
			l.fail(fmt.Errorf("connection to %s: no sign of life", l.f.RemoteAddr()))
			return
		case d > pingAfter:
			go l.f.send(framePing, 0)
		}
	}
}

func (l *link) ask(ctx context.Context, path string, parts ...[]byte) result {
	a := asked{ch: make(chan result, 1), lane: &l.line[laneOf(path)]}
	for _, p := range parts {
		a.size += len(p)
	}
	l.mu.Lock()
	if l.err == nil && (len(a.lane.queue) > 0 || !a.lane.fits(a.size)) {
		t := &turn{size: a.size, ch: make(chan struct{})}
		a.lane.queue = append(a.lane.queue, t)
		l.mu.Unlock()
		select {
		case <-t.ch:
			l.mu.Lock()
		case <-ctx.Done():
			l.mu.Lock()
			if l.err == nil && !a.lane.drop(t) {
				a.lane.give(a.size) // it was its turn just then
			}
			l.mu.Unlock()
			return result{err: ctx.Err()}
		}
	} else if l.err == nil {
		a.lane.take(a.size)
	}
	if l.err != nil {
		defer l.mu.Unlock()
		return result{err: l.err}
	}
	id := l.next.Add(1)
	l.waiting[id] = a
	l.mu.Unlock()
	if err := l.f.send(frameRequest, id, parts...); err != nil {
		l.fail(err)
	}
	select {
	case r := <-a.ch:
		return r
	case <-ctx.Done():
		// It counts until the other side is done with it, which answers all.
		go l.f.send(frameCancel, id)
		return result{err: ctx.Err()}
	}
}

// links are the connections to one address: one for short requests, and up to
// bulkLinks for long ones.
type links struct {
	mu      sync.Mutex
	list    [1 + bulkLinks]*link
	dialing [1 + bulkLinks]chan struct{}
	failed  [1 + bulkLinks]error
}

const bulkLinks = 4

type pool struct {
	dial func(ctx context.Context, addr string) (net.Conn, error)
	idle time.Duration // then an unused connection is closed
	// changes goes up when this part shows other certificates than before.
	changes func() int64
	routes  *Routes
	mu      sync.Mutex
	m       map[string]*links
}

func (p *pool) to(addr string) *links {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.m[addr]
	if l == nil {
		l = &links{}
		p.m[addr] = l
	}
	return l
}

func (p *pool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ls := range p.m {
		ls.mu.Lock()
		for i, l := range ls.list {
			if l != nil {
				l.fail(net.ErrClosed)
				ls.list[i] = nil
			}
		}
		ls.mu.Unlock()
	}
}

// link returns a connection, making one if need be. Its busy count includes the
// caller, who takes itself off.
func (p *pool) link(ctx context.Context, addr string, bulk bool) (*link, error) {
	ls := p.to(addr)
	ls.mu.Lock()
	at := 0
	if bulk {
		at = 1
		least := int32(1 << 30)
		for i := 1; i < len(ls.list); i++ {
			n := int32(0)
			if l := ls.list[i]; l != nil {
				n = l.busy.Load()
			}
			if n < least {
				at, least = i, n
			}
			if n == 0 {
				break
			}
		}
	}
	for {
		if l := ls.list[at]; l != nil {
			l.mu.Lock()
			ok := l.err == nil
			l.mu.Unlock()
			if ok && (l.changes != p.changes() || l.via != p.routes.via(addr)) {
				go l.retire()
				ok = false
			}
			if ok {
				l.busy.Add(1)
				ls.mu.Unlock()
				return l, nil
			}
			ls.list[at] = nil
		}
		ch := ls.dialing[at]
		mine := ch == nil
		if mine {
			ch = make(chan struct{})
			ls.dialing[at] = ch
			// Whoever asked first may give up, so this has its own limit.
			go func() {
				dctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				changes := p.changes()
				c, via, err := p.routes.connect(dctx, addr, p.dial)
				ls.mu.Lock()
				if ls.failed[at] = err; err == nil {
					l := &link{f: &framed{Conn: c, w: bufio.NewWriterSize(c, 64<<10)}, waiting: map[uint64]asked{}, changes: changes, via: via}
					if t, ok := c.(*tls.Conn); ok {
						cs := t.ConnectionState()
						l.who = peerOf(&cs)
					}
					l.last.Store(since())
					ls.list[at] = l
					go l.read()
					go l.watch(ls, at, p.idle)
				}
				ls.dialing[at] = nil
				close(ch)
				ls.mu.Unlock()
			}()
		}
		ls.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		ls.mu.Lock()
		if err := ls.failed[at]; err != nil && ls.list[at] == nil {
			ls.mu.Unlock()
			return nil, err
		}
	}
}

// retire closes a connection that nothing new is asked over, once all that was
// asked has its answer.
func (l *link) retire() {
	for l.busy.Load() > 0 {
		time.Sleep(50 * time.Millisecond)
	}
	l.fail(net.ErrClosed)
}

// ask sends a request and returns the status and body of the answer.
func (p *pool) ask(ctx context.Context, method, addr, path, header string, body []byte) (int, []byte, error) {
	m := 0
	for m < len(methods) && methods[m] != method {
		m++
	}
	if m == len(methods) || len(path) > 1<<16-1 || len(header) > 255 {
		return 0, nil, fmt.Errorf("%s %s can't be asked", method, path)
	}
	head := make([]byte, 0, 4+len(path)+len(header))
	head = binary.BigEndian.AppendUint16(append(head, byte(m)), uint16(len(path)))
	head = append(append(head, path...), byte(len(header)))
	head = append(head, header...)
	l, err := p.link(ctx, addr, len(body) > bulky || method == http.MethodGet)
	if err != nil {
		return 0, nil, err
	}
	defer l.busy.Add(-1)
	if !l.who.serves(method, path) {
		return 0, nil, imposter(l.who)
	}
	at, _, _ := strings.Cut(path, "?")
	r := l.ask(ctx, at, head, body)
	return r.status, r.body, r.err
}

// headerOf is the one header that goes with a request.
func headerOf(path string) string {
	if strings.HasPrefix(path, "/chunk/") {
		return Copying
	}
	return headerCluster
}
