package ui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
)

// The API for other programs is the one that the page uses. They sign in with a
// user's token instead of a login. What it has is described in
// assets/apidocs/openapi.yaml, which a test compares with what there is here.

// VersionHeader is how a request says which version of the API it is for, and how
// every answer says which one it is of.
const VersionHeader = "X-SennitFS-Api-Version"

// apiVersions are those that are served, the oldest first. A request that doesn't
// say gets that one, so that a program goes on working. A change that a program
// could trip over needs another version, which is the day it was made. Something
// more in an answer isn't one.
var apiVersions = []string{"2027-01-01"}

// versioned settles the version of requests to the API.
func versioned(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			v := r.Header.Get(VersionHeader)
			if v == "" {
				v = apiVersions[0]
			}
			if !slices.Contains(apiVersions, v) {
				w.Header().Set(VersionHeader, apiVersions[len(apiVersions)-1])
				reply(w, http.StatusBadRequest, problem{"This server doesn't have version " + shown(v) + " of the API. It has: " + strings.Join(apiVersions, ", ") + ".", "api-version"})
				return
			}
			w.Header().Set(VersionHeader, v)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) getBucket(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	b, err := s.c.Bucket(ctx, r.PathValue("bucket"))
	if err != nil {
		return err
	}
	x := toBucket(b)
	x.Open = whoAsks(r).opens(b.Name)
	reply(w, http.StatusOK, x)
	return nil
}

func (s *server) getUser(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	u, err := s.findUser(ctx, r.PathValue("key"))
	if err != nil {
		return err
	}
	reply(w, http.StatusOK, toUser(u))
	return nil
}

// createAPIToken makes a user's token for the API and shows it, this once. One that
// the user had stops working.
func (s *server) createAPIToken(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	u, err := s.findUser(ctx, r.PathValue("key"))
	if err != nil {
		return err
	}
	if !u.API {
		return bad("This user may not use the API.")
	}
	token, err := s.c.NewAPIToken(ctx, *u)
	if err != nil {
		return err
	}
	s.known.forget()
	s.log.Info("ui: API token made", "key", u.Key)
	reply(w, http.StatusCreated, map[string]string{"apiToken": token})
	return nil
}

// policy gives a bucket's S3 policy, as it was set.
func (s *server) policy(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	p, err := s.c.Policy(ctx, r.PathValue("bucket"))
	if err != nil {
		return err
	}
	if p.Text == "" {
		return notFound("This bucket has no policy.")
	}
	reply(w, http.StatusOK, json.RawMessage(p.Text))
	return nil
}

func (s *server) setPolicy(w http.ResponseWriter, r *http.Request) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return &meta.Error{Code: meta.TooBig}
		}
		return bad("The request can't be read.")
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return bad("The policy is missing.")
	}
	return s.putPolicy(w, r, string(b))
}

func (s *server) deletePolicy(w http.ResponseWriter, r *http.Request) error {
	return s.putPolicy(w, r, "")
}

func (s *server) putPolicy(w http.ResponseWriter, r *http.Request, text string) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	name := r.PathValue("bucket")
	if _, err := s.c.SetPolicy(ctx, name, text); err != nil {
		return err
	}
	s.log.Info("ui: bucket policy set", "bucket", name, "bytes", len(text))
	reply(w, http.StatusOK, struct{}{})
	return nil
}

// forget takes a chunk server that won't come back out of the cluster. The master
// refuses while that would lose anything.
func (s *server) forget(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	id := r.PathValue("id")
	if err := s.c.Do(ctx, "server-forget", &meta.ForgetServer{ID: id}, nil); err != nil {
		return err
	}
	s.log.Info("ui: chunk server forgotten", "server", id)
	reply(w, http.StatusOK, struct{}{})
	return nil
}
