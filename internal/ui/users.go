package ui

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/paularlott/sennit/internal/meta"
)

// user is a user as the page sees one: without the secret, which the masters
// don't give out.
type user struct {
	Name   string       `json:"name"`
	Key    string       `json:"key"`
	Admin  bool         `json:"admin"`
	UID    uint32       `json:"uid"`
	GID    uint32       `json:"gid"`
	Grants []meta.Grant `json:"grants"`
}

type userInput struct {
	Name   string       `json:"name"`
	Admin  bool         `json:"admin"`
	UID    uint32       `json:"uid"`
	GID    uint32       `json:"gid"`
	Grants []meta.Grant `json:"grants"`
}

func toUser(u *meta.User) user {
	return user{Name: u.Name, Key: u.Key, Admin: u.Admin, UID: u.UID, GID: u.GID, Grants: append([]meta.Grant{}, u.Grants...)}
}

func (in *userInput) check() error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 100 {
		return bad("A user needs a name of at most 100 characters.")
	}
	if len(in.Grants) > 1000 {
		return bad("Too many buckets.")
	}
	seen := map[string]bool{}
	for _, g := range in.Grants {
		if g.Bucket == "" || len(g.Bucket) > 63 || seen[g.Bucket] {
			return bad("Each bucket can be listed once.")
		}
		seen[g.Bucket] = true
	}
	return nil
}

func (s *server) users(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	l, err := s.c.Users(ctx)
	if err != nil {
		return err
	}
	out := []user{}
	for _, u := range l {
		out = append(out, toUser(u))
	}
	slices.SortFunc(out, func(a, b user) int {
		if n := strings.Compare(a.Name, b.Name); n != 0 {
			return n
		}
		return strings.Compare(a.Key, b.Key)
	})
	reply(w, http.StatusOK, out)
	return nil
}

// createUser is the one answer that has a secret in it. It isn't logged and
// can't be asked for again.
func (s *server) createUser(w http.ResponseWriter, r *http.Request) error {
	var in userInput
	if err := input(r, &in); err != nil {
		return err
	}
	if err := in.check(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	n, err := s.c.PutUser(ctx, meta.User{Name: in.Name, Admin: in.Admin, UID: in.UID, GID: in.GID, Grants: in.Grants}, "")
	if err != nil {
		return err
	}
	s.log.Info("ui: user created", "name", in.Name, "key", n.User.Key, "admin", in.Admin)
	reply(w, http.StatusCreated, map[string]string{"key": n.User.Key, "secret": n.Secret})
	return nil
}

func (s *server) findUser(ctx context.Context, key string) (*meta.User, error) {
	l, err := s.c.Users(ctx)
	if err != nil {
		return nil, err
	}
	for _, u := range l {
		if u.Key == key {
			return u, nil
		}
	}
	return nil, notFound("There is no such user.")
}

func (s *server) updateUser(w http.ResponseWriter, r *http.Request) error {
	var in userInput
	if err := input(r, &in); err != nil {
		return err
	}
	if err := in.check(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	u, err := s.findUser(ctx, r.PathValue("key"))
	if err != nil {
		return err
	}
	u.Name, u.Admin, u.UID, u.GID, u.Grants, u.Secret = in.Name, in.Admin, in.UID, in.GID, in.Grants, nil
	// With no secret given the user keeps the one it has.
	if _, err := s.c.PutUser(ctx, *u, ""); err != nil {
		return err
	}
	s.log.Info("ui: user changed", "name", u.Name, "key", u.Key, "admin", u.Admin)
	reply(w, http.StatusOK, toUser(u))
	return nil
}

func (s *server) deleteUser(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	key := r.PathValue("key")
	if err := s.c.DeleteUser(ctx, key); err != nil {
		return err
	}
	s.log.Info("ui: user deleted", "key", key)
	reply(w, http.StatusOK, struct{}{})
	return nil
}
