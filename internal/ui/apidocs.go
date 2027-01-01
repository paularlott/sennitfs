package ui

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"time"
)

// docsCSP is for the API's documentation alone. Redoc, which draws it, makes its
// styles while it runs, and searches in a worker that it makes itself. Like the
// other pages it gets nothing from anywhere else.
const docsCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; " +
	"connect-src 'self'; worker-src 'self' blob:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// apidocs serves the API's documentation, to anyone: it has nothing of the cluster.
func apidocs(mux *http.ServeMux) {
	mux.HandleFunc("GET /apidocs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/apidocs/", http.StatusMovedPermanently)
	})
	file := func(pattern, name, kind string) {
		b := asset("assets/apidocs/" + name)
		tag, packed := etag(b), strings.HasSuffix(name, ".gz")
		mux.HandleFunc("GET /apidocs/"+pattern, func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Content-Security-Policy", docsCSP)
			h.Set("Content-Type", kind)
			h.Set("Cache-Control", "no-cache")
			h.Set("ETag", tag)
			if packed {
				h.Set("Vary", "Accept-Encoding")
				if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") { // no browser
					h.Del("ETag")
					if z, err := gzip.NewReader(bytes.NewReader(b)); err == nil {
						io.Copy(w, z)
					}
					return
				}
				h.Set("Content-Encoding", "gzip")
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
		})
	}
	file("{$}", "index.html", "text/html; charset=utf-8")
	file("apidocs.js", "apidocs.js", "text/javascript; charset=utf-8")
	file("apidocs.css", "apidocs.css", "text/css; charset=utf-8")
	file("redoc.js", "redoc.js.gz", "text/javascript; charset=utf-8")
	file("openapi.yaml", "openapi.yaml", "application/yaml; charset=utf-8")
}
