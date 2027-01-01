package ui

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// user is a user as the page sees one: without the secret, which the masters
// don't give out.
type user struct {
	Name   string       `json:"name"`
	Key    string       `json:"key"`
	Admin  bool         `json:"admin"`
	Grants []meta.Grant `json:"grants"` // over S3
	Mounts []meta.Grant `json:"mounts"` // with a token
	UID    uint32       `json:"uid"`    // 0 for none
	GIDs   []uint32     `json:"gids"`
	UI     string       `json:"ui"` // "", read or write
	// Control is what the next token will have. Token is what the one there is
	// has: "" for none, mount or control.
	Control bool   `json:"control"`
	Token   string `json:"token"`
	API     bool   `json:"api"`      // may use the API
	HasAPI  bool   `json:"apiToken"` // and has a token for it
}

type userInput struct {
	Name   string       `json:"name"`
	Admin  bool         `json:"admin"`
	Grants []meta.Grant `json:"grants"`
	Mounts []meta.Grant `json:"mounts"`
	UID    uint32       `json:"uid"`
	GIDs   []uint32     `json:"gids"`
	UI     string       `json:"ui"`
	// Control is whether their token may look after the cluster.
	Control bool `json:"control"`
	// API is whether they may use the API, which needs access to the web UI.
	API bool `json:"api"`
	// Password is a new one for the web UI. With none the user keeps their own,
	// or gets one that is made up.
	Password string `json:"password"`
}

func toUser(u *meta.User) user {
	return user{Name: u.Name, Key: u.Key, Admin: u.Admin, Grants: append([]meta.Grant{}, u.Grants...), Mounts: append([]meta.Grant{}, u.Mounts...), UID: u.UID, GIDs: append([]uint32{}, u.GIDs...), UI: u.UI, Control: u.Control, Token: u.Token, API: u.API, HasAPI: len(u.APIToken) > 0}
}

func (in *userInput) check() error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 100 {
		return bad("Enter a name of up to 100 characters.")
	}
	if in.UI != "" && in.UI != meta.UIRead && in.UI != meta.UIWrite {
		return bad("Web UI access is empty, read or write.")
	}
	if in.UI == "" {
		in.Password = ""
		if in.API {
			return bad("The API needs access to the web UI, as it allows the same.")
		}
	}
	for _, l := range [][]meta.Grant{in.Grants, in.Mounts} {
		if len(l) > 1000 {
			return bad("Too many buckets.")
		}
		seen := map[string]bool{}
		for _, g := range l {
			if g.Bucket == "" || len(g.Bucket) > 63 || seen[g.Bucket] {
				return bad("Each bucket can be listed once.")
			}
			seen[g.Bucket] = true
		}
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
	n, err := s.c.PutAccount(ctx, meta.User{Name: in.Name, Admin: in.Admin, Grants: in.Grants, Mounts: in.Mounts, UID: in.UID, GIDs: in.GIDs, UI: in.UI, Control: in.Control, API: in.API}, "", in.Password, true)
	if err != nil {
		return err
	}
	s.known.forget()
	s.log.Info("ui: user created", "name", in.Name, "key", n.User.Key, "admin", in.Admin, "ui", in.UI)
	made := map[string]string{"key": n.User.Key, "password": madeUp(n, &in)}
	if n.User.UsesS3() {
		made["secret"] = n.Secret
	}
	reply(w, http.StatusCreated, made)
	return nil
}

// madeUp is the password that a user got here, "" if it was given or stays.
func madeUp(n *meta.NewUser, in *userInput) string {
	if in.Password != "" {
		return ""
	}
	return n.Password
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

// staysOne refuses a change after which nobody could do everything here any more.
func (s *server) staysOne(ctx context.Context, key string) error {
	l, err := s.c.Users(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(l, func(u *meta.User) bool { return u.Key == key && mayAll(u) }) &&
		!slices.ContainsFunc(l, func(u *meta.User) bool { return u.Key != key && mayAll(u) }) {
		return &refusal{http.StatusConflict, "This is the only user with full access to the web UI. Create another one first."}
	}
	return nil
}

// updateUser changes what is given, and leaves the rest as it is.
func (s *server) updateUser(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	u, err := s.findUser(ctx, r.PathValue("key"))
	if err != nil {
		return err
	}
	in := userInput{Name: u.Name, Admin: u.Admin, Grants: slices.Clone(u.Grants), Mounts: slices.Clone(u.Mounts), UID: u.UID, GIDs: slices.Clone(u.GIDs), UI: u.UI, Control: u.Control, API: u.API}
	if err := input(r, &in); err != nil {
		return err
	}
	if err := in.check(); err != nil {
		return err
	}
	hadS3 := u.UsesS3()
	u.Name, u.Admin, u.Grants, u.Mounts, u.Secret, u.UID, u.GIDs = in.Name, in.Admin, in.Grants, in.Mounts, nil, in.UID, in.GIDs
	fresh := u.UI == ""
	u.UI, u.Control, u.API = in.UI, in.Control, in.API
	if !mayAll(u) {
		if err := s.staysOne(ctx, u.Key); err != nil {
			return err
		}
	}
	// With none given the user keeps the one it has, which was only shown if it was
	// good for something.
	secret := ""
	if !hadS3 && u.UsesS3() {
		secret = client.NewSecret()
	}
	n, err := s.c.PutAccount(ctx, *u, secret, in.Password, fresh)
	if err != nil {
		return err
	}
	if !u.API {
		u.APIToken = nil
	}
	s.known.forget()
	s.log.Info("ui: user changed", "name", u.Name, "key", u.Key, "admin", u.Admin, "ui", u.UI)
	reply(w, http.StatusOK, struct {
		user
		Password string `json:"password"`
		Secret   string `json:"secret"`
	}{toUser(u), madeUp(n, &in), secret})
	return nil
}

func (s *server) deleteUser(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	key := r.PathValue("key")
	if err := s.staysOne(ctx, key); err != nil {
		return err
	}
	if err := s.c.DeleteUser(ctx, key); err != nil {
		return err
	}
	s.known.forget()
	s.log.Info("ui: user deleted", "key", key)
	reply(w, http.StatusOK, struct{}{})
	return nil
}

// createSecret makes a user another S3 secret key and shows it, this once. The one
// before stops working.
func (s *server) createSecret(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	u, err := s.findUser(ctx, r.PathValue("key"))
	if err != nil {
		return err
	}
	if !u.UsesS3() {
		return bad("This user has no access over S3.")
	}
	secret := client.NewSecret()
	if _, err := s.c.PutUser(ctx, *u, secret); err != nil {
		return err
	}
	s.log.Info("ui: S3 key made", "key", u.Key)
	reply(w, http.StatusCreated, map[string]string{"key": u.Key, "secret": secret})
	return nil
}

// createToken makes a user's token and shows it, this once. One that the user had
// stops working.
func (s *server) createToken(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	p, err := wire.NewToken(ctx, r.PathValue("key"), s.c.Do)
	if err != nil {
		return err
	}
	s.log.Info("ui: token made", "key", r.PathValue("key"))
	reply(w, http.StatusCreated, map[string]string{"token": p.Token()})
	return nil
}

func (s *server) deleteToken(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	if err := s.c.RevokeToken(ctx, r.PathValue("key")); err != nil {
		return err
	}
	s.log.Info("ui: token revoked", "key", r.PathValue("key"))
	reply(w, http.StatusOK, struct{}{})
	return nil
}
