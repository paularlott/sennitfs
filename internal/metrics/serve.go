package metrics

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
)

// Handler serves /metrics, /livez and /readyz, on a listener of their own and not
// where masters and chunk servers talk to each other. token is the hash of what
// /metrics asks for, nil for nothing. dead and unready say what is wrong, if
// anything is.
func Handler(token *[32]byte, text func() []byte, dead func() []string, unready func(context.Context) []string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if !may(token, r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "this needs the token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", ContentType)
		w.Write(text())
	})
	// These say nothing that is worth hiding, and who asks often can't send a token.
	say := func(fn func(context.Context) []string, well string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			if l := fn(r.Context()); len(l) > 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprintln(w, strings.Join(l, "\n"))
				return
			}
			fmt.Fprintln(w, well)
		}
	}
	mux.HandleFunc("GET /livez", say(func(context.Context) []string { return dead() }, "alive"))
	mux.HandleFunc("GET /readyz", say(unready, "ready"))
	return mux
}

func may(token *[32]byte, r *http.Request) bool {
	if token == nil {
		return true
	}
	kind, t, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	h := sha256.Sum256([]byte(strings.TrimSpace(t)))
	return subtle.ConstantTimeCompare(h[:], token[:]) == 1 && strings.EqualFold(kind, "Bearer")
}
