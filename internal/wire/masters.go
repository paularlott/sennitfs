package wire

import (
	"context"
	"io"
	"net/http"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
)

// headerCluster carries the cluster that whoever asks a master belongs to.
const headerCluster = "X-SennitFS-Cluster"

// LogTransport carries the log's requests to other masters.
type LogTransport struct{ c *Caller }

func NewLogTransport(c *Caller) *LogTransport { return &LogTransport{c} }

func send[Out any](t *LogTransport, ctx context.Context, peer mlog.Member, what string, in any) (*Out, error) {
	out := new(Out)
	return out, t.c.Call(ctx, peer.Addr, "/log/"+what, in, out)
}

func (t *LogTransport) Prepare(ctx context.Context, peer mlog.Member, r *mlog.PrepareReq) (*mlog.PrepareResp, error) {
	return send[mlog.PrepareResp](t, ctx, peer, "prepare", r)
}
func (t *LogTransport) Append(ctx context.Context, peer mlog.Member, r *mlog.AppendReq) (*mlog.AppendResp, error) {
	return send[mlog.AppendResp](t, ctx, peer, "append", r)
}
func (t *LogTransport) Fetch(ctx context.Context, peer mlog.Member, r *mlog.FetchReq) (*mlog.FetchResp, error) {
	return send[mlog.FetchResp](t, ctx, peer, "fetch", r)
}
func (t *LogTransport) Confirm(ctx context.Context, peer mlog.Member, r *mlog.ConfirmReq) (*mlog.ConfirmResp, error) {
	return send[mlog.ConfirmResp](t, ctx, peer, "confirm", r)
}
func (t *LogTransport) Ask(ctx context.Context, peer mlog.Member, r *mlog.AskReq) (*mlog.AskResp, error) {
	return send[mlog.AskResp](t, ctx, peer, "ask", r)
}
func (t *LogTransport) Snapshot(ctx context.Context, peer mlog.Member) (io.ReadCloser, error) {
	r, err := t.c.Do(ctx, http.MethodGet, peer.Addr, "/log/snapshot", nil)
	if err != nil {
		return nil, err
	}
	return r.Body, nil
}

// ServeLog answers other masters' requests. node is nil until it has started.
func ServeLog(mux *http.ServeMux, node func() *mlog.Node, state mlog.StateMachine) {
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
		if node() == nil {
			Fail(w, &meta.Error{Code: meta.Unavailable, Text: "starting"})
			return
		}
		in.ServeHTTP(w, r)
	})
}

// OfCluster refuses requests of those that belong to another cluster than this
// master: one that lost its data and was started as a new cluster by mistake
// must not have chunks deleted that it doesn't know of.
func OfCluster(cluster func() string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if theirs, ours := r.Header.Get(headerCluster), cluster(); theirs != "" && ours != "" && theirs != ours {
			Fail(w, &meta.Error{Code: meta.Unavailable, Text: "this master is of another cluster"})
			return
		}
		h.ServeHTTP(w, r)
	})
}
