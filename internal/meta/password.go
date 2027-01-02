package meta

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Passwords for the web UI. The active master hashes and compares them, so the
// hash is in the log and in the state, and never goes to anybody else.

const (
	// What Argon2id takes: the second choice of RFC 9106, for when 2 GiB is too much.
	// These can be changed: each hash has those it was made with, and is made anew
	// when its user signs in next.
	argonTime    = 3
	argonMemory  = 64 << 10 // KiB
	argonThreads = 4

	rounds   = 600_000 // of PBKDF2, as until 0.12
	saltSize = 16

	minPassword = 8
	maxPassword = 1000 // bytes
)

// GoodPassword says whether a password is long enough, and not too long.
func GoodPassword(p string) bool {
	return utf8.RuneCountInString(p) >= minPassword && len(p) <= maxPassword
}

// HashPassword returns what is kept of a password: how it is hashed, a salt and the
// hash, as text in the usual form.
func HashPassword(p string) ([]byte, error) {
	if !GoodPassword(p) {
		return nil, errf(Invalid, "a password has at least %d characters, and at most %d bytes", minPassword, maxPassword)
	}
	salt := make([]byte, saltSize)
	rand.Read(salt)
	return argon(argonTime, argonMemory, argonThreads, salt, p), nil
}

var b64 = base64.RawStdEncoding

func argon(time, memory uint32, threads uint8, salt []byte, p string) []byte {
	h := argon2.IDKey([]byte(p), salt, time, memory, threads, sha256.Size)
	return fmt.Appendf(nil, "%s%s$%s", argonStart(time, memory, threads), b64.EncodeToString(salt), b64.EncodeToString(h))
}

func argonStart(time, memory uint32, threads uint8) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$", argon2.Version, memory, time, threads)
}

// outdated says whether a hash isn't made as HashPassword does now.
func outdated(hash []byte) bool {
	return !strings.HasPrefix(string(hash), argonStart(argonTime, argonMemory, argonThreads))
}

func isPassword(hash []byte, p string) bool {
	if l := strings.Split(string(hash), "$"); len(l) == 6 && l[1] == "argon2id" {
		var version int
		var time, memory uint32
		var threads uint8
		if _, err := fmt.Sscanf(l[2]+" "+l[3], "v=%d m=%d,t=%d,p=%d", &version, &memory, &time, &threads); err != nil || version != argon2.Version || time == 0 || threads == 0 {
			return false
		}
		salt, err := b64.DecodeString(l[4])
		return err == nil && subtle.ConstantTimeCompare(argon(time, memory, threads, salt, p), hash) == 1
	}
	// Until 0.12: the rounds, a salt and the hash of PBKDF2.
	if len(hash) != 4+saltSize+sha256.Size {
		return false
	}
	h, err := pbkdf2.Key(sha256.New, p, hash[4:4+saltSize], int(binary.BigEndian.Uint32(hash)), sha256.Size)
	return err == nil && subtle.ConstantTimeCompare(h, hash[4+saltSize:]) == 1
}

// nobody is compared with when there is no such user, so that this takes as long.
var nobody = fmt.Appendf(nil, "%s%s$%s", argonStart(argonTime, argonMemory, argonThreads), b64.EncodeToString(make([]byte, saltSize)), b64.EncodeToString(make([]byte, sha256.Size)))

// comparing lets few be compared at a time: each takes 64 MiB and some work, and
// the master has other.
var comparing = make(chan struct{}, 2)

// rehashLevel is the version since which masters know of PutUser.Rehash.
const rehashLevel = 13

// Login returns who has this name and password and may use the web UI. If their
// password is hashed as it isn't any more, there is a command that replaces it.
func (s *State) Login(ctx context.Context, q *QLogin) (*User, *PutUser, error) {
	if len(q.Password) > maxPassword {
		return nil, nil, errf(Denied, "wrong name or password")
	}
	level := 0
	var u *User
	if err := s.View(func(v *View) error {
		level = v.Info().Level
		for _, x := range v.Users() {
			if x.UI != "" && x.Name == q.Name {
				u = x
			}
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	select {
	case comparing <- struct{}{}:
		defer func() { <-comparing }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	hash := nobody
	if u != nil {
		hash = u.Password
	}
	if !isPassword(hash, q.Password) || u == nil {
		return nil, nil, errf(Denied, "wrong name or password")
	}
	var anew *PutUser
	if level >= rehashLevel && outdated(hash) {
		if h, err := HashPassword(q.Password); err == nil {
			anew = &PutUser{User: User{Key: u.Key, Password: h}, Was: hash, Rehash: true}
		}
	}
	u.Hide()
	return u, anew, nil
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
	if _, _, err := s.Login(ctx, &QLogin{Name: name, Password: n.Was}); err != nil {
		return nil, err
	}
	h, err := HashPassword(n.Password)
	if err != nil {
		return nil, err
	}
	return &PutUser{User: User{Key: n.User.Key, Password: h}, Was: was}, nil
}
