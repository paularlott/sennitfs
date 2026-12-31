package meta

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"unicode/utf8"
)

// Passwords for the web UI. The active master hashes and compares them, so the
// hash is in the log and in the state, and never goes to anybody else.

const (
	rounds   = 600_000 // of PBKDF2, about 0.1 s
	saltSize = 16

	minPassword = 8
	maxPassword = 1000 // bytes
)

// GoodPassword says whether a password is long enough, and not too long.
func GoodPassword(p string) bool {
	return utf8.RuneCountInString(p) >= minPassword && len(p) <= maxPassword
}

// HashPassword returns what is kept of a password: rounds, salt and hash.
func HashPassword(p string) ([]byte, error) {
	if !GoodPassword(p) {
		return nil, errf(Invalid, "a password has at least %d characters, and at most %d bytes", minPassword, maxPassword)
	}
	b := make([]byte, 4+saltSize)
	binary.BigEndian.PutUint32(b, rounds)
	rand.Read(b[4:])
	return hashed(b, p)
}

// hashed returns what start begins with, and the hash.
func hashed(start []byte, p string) ([]byte, error) {
	h, err := pbkdf2.Key(sha256.New, p, start[4:4+saltSize], int(binary.BigEndian.Uint32(start)), sha256.Size)
	return append(start[:4+saltSize:4+saltSize], h...), err
}

func isPassword(hash []byte, p string) bool {
	if len(hash) != 4+saltSize+sha256.Size {
		return false
	}
	h, err := hashed(hash, p)
	return err == nil && subtle.ConstantTimeCompare(h, hash) == 1
}

// nobody is compared with when there is no such user, so that this takes as long.
var nobody = make([]byte, 4+saltSize+sha256.Size)

func init() { binary.BigEndian.PutUint32(nobody, rounds) }

// comparing lets few be compared at a time: it is work, and the master has other.
var comparing = make(chan struct{}, 2)

// Login returns who has this name and password and may use the web UI.
func (s *State) Login(ctx context.Context, q *QLogin) (*User, error) {
	if len(q.Password) > maxPassword {
		return nil, errf(Denied, "wrong name or password")
	}
	var u *User
	if err := s.View(func(v *View) error {
		for _, x := range v.Users() {
			if x.UI != "" && x.Name == q.Name {
				u = x
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	select {
	case comparing <- struct{}{}:
		defer func() { <-comparing }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	hash := nobody
	if u != nil {
		hash = u.Password
	}
	if !isPassword(hash, q.Password) || u == nil {
		return nil, errf(Denied, "wrong name or password")
	}
	u.Hide()
	return u, nil
}

// Hide takes out what no answer may have.
func (u *User) Hide() { u.Secret, u.Password = nil, nil }

// NewPassword checks the password that a user had, and returns the command that
// gives them the new one and changes nothing else.
func (s *State) NewPassword(ctx context.Context, n *NewUser) (*PutUser, error) {
	var name string
	var was []byte
	if err := s.View(func(v *View) error {
		if u, ok := v.User(n.User.Key); ok && u.UI != "" {
			name, was = u.Name, u.Password
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if _, err := s.Login(ctx, &QLogin{Name: name, Password: n.Was}); err != nil {
		return nil, err
	}
	h, err := HashPassword(n.Password)
	if err != nil {
		return nil, err
	}
	return &PutUser{User: User{Key: n.User.Key, Password: h}, Was: was}, nil
}
