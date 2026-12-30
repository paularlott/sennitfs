package wire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/mlog"
)

const headerMasters = "X-Sennit-Masters"

// digest identifies a list of masters. Majorities of different lists needn't
// have a master in common, so masters talk only to those with the same one.
func digest(masters []Peer) string {
	h := sha256.New()
	for _, m := range masters {
		fmt.Fprintf(h, "%q ", m.ID)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// LogTransport carries the log's requests to other masters.
type LogTransport struct {
	c       *Caller
	masters string // their digest
	node    func() *mlog.Node
	addr    map[string]string
}

func NewLogTransport(c *Caller, masters []Peer, node func() *mlog.Node) *LogTransport {
	t := &LogTransport{c: c, masters: digest(masters), node: node, addr: map[string]string{}}
	for _, m := range masters {
		t.addr[m.ID] = m.Addr
	}
	return t
}

// none stands for no history in the header.
const none = "?"

// caller says which masters this one knows, and which history it is of.
func (t *LogTransport) caller() *Caller {
	h, ok := t.node().History()
	if !ok {
		h = none
	}
	return t.c.With(headerMasters, t.masters+" "+h)
}

// check ends this master's part if another one says that its history is over.
func (t *LogTransport) check(err error) error {
	if meta.CodeOf(err) == meta.Replaced {
		var e *meta.Error
		errors.As(err, &e)
		t.node().Meet(e.Text, true)
	}
	return err
}

func send[Out any](t *LogTransport, ctx context.Context, peer, what string, in any) (*Out, error) {
	out := new(Out)
	return out, t.check(t.caller().Call(ctx, t.addr[peer], "/log/"+what, in, out))
}

func (t *LogTransport) Prepare(ctx context.Context, peer string, r *mlog.PrepareReq) (*mlog.PrepareResp, error) {
	return send[mlog.PrepareResp](t, ctx, peer, "prepare", r)
}
func (t *LogTransport) Append(ctx context.Context, peer string, r *mlog.AppendReq) (*mlog.AppendResp, error) {
	return send[mlog.AppendResp](t, ctx, peer, "append", r)
}
func (t *LogTransport) Fetch(ctx context.Context, peer string, r *mlog.FetchReq) (*mlog.FetchResp, error) {
	return send[mlog.FetchResp](t, ctx, peer, "fetch", r)
}
func (t *LogTransport) Confirm(ctx context.Context, peer string, r *mlog.ConfirmReq) (*mlog.ConfirmResp, error) {
	return send[mlog.ConfirmResp](t, ctx, peer, "confirm", r)
}
func (t *LogTransport) Ask(ctx context.Context, peer string, r *mlog.AskReq) (*mlog.AskResp, error) {
	return send[mlog.AskResp](t, ctx, peer, "ask", r)
}
func (t *LogTransport) Snapshot(ctx context.Context, peer string) (io.ReadCloser, error) {
	r, err := t.caller().Do(ctx, http.MethodGet, t.addr[peer], "/log/snapshot", nil)
	if err != nil {
		return nil, t.check(err)
	}
	return r.Body, nil
}

// ServeLog answers other masters' requests. node is nil until it has started.
func ServeLog(mux *http.ServeMux, masters []Peer, node func() *mlog.Node, state mlog.StateMachine) {
	want := digest(masters)
	in := http.NewServeMux()
	Handle(in, "/log/prepare", func(_ context.Context, r *mlog.PrepareReq) (any, error) { return node().HandlePrepare(r) })
	Handle(in, "/log/append", func(_ context.Context, r *mlog.AppendReq) (any, error) { return node().HandleAppend(r) })
	Handle(in, "/log/fetch", func(_ context.Context, r *mlog.FetchReq) (any, error) { return node().HandleFetch(r) })
	Handle(in, "/log/confirm", func(_ context.Context, r *mlog.ConfirmReq) (any, error) { return node().HandleConfirm(r) })
	Handle(in, "/log/ask", func(_ context.Context, r *mlog.AskReq) (any, error) { return node().HandleAsk(r) })
	in.HandleFunc("GET /log/snapshot", func(w http.ResponseWriter, r *http.Request) {
		// Its checksum at the end tells the receiver whether it is complete.
		state.Snapshot(w)
	})
	mux.HandleFunc("/log/", func(w http.ResponseWriter, r *http.Request) {
		masters, history, _ := strings.Cut(r.Header.Get(headerMasters), " ")
		if masters != want {
			Fail(w, &meta.Error{Code: meta.Denied, Text: "this master is configured with another list of masters"})
			return
		}
		if node() == nil {
			Fail(w, &meta.Error{Code: meta.Unavailable, Text: "starting"})
			return
		}
		if ours, err := node().Meet(history, history != none); err != nil {
			e := &meta.Error{Code: meta.Unavailable, Text: err.Error()}
			if ours != "" {
				e = &meta.Error{Code: meta.Replaced, Text: ours}
			}
			Fail(w, e)
			return
		}
		in.ServeHTTP(w, r)
	})
}
