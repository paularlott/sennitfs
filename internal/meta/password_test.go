package meta

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

func TestPassword(t *testing.T) {
	a, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := HashPassword("correct horse")
	if bytes.Equal(a, b) || bytes.Contains(a, []byte("horse")) {
		t.Error("the same password has the same hash, or is in it")
	}
	before := bytes.Clone(a)
	if !isPassword(a, "correct horse") || isPassword(a, "correct horsf") || isPassword(a, "") || isPassword(nil, "") || isPassword(nobody, "") {
		t.Error("compared wrongly")
	}
	if !bytes.Equal(a, before) {
		t.Error("comparing changed it")
	}
	for _, p := range []string{"", "seven c", strings.Repeat("x", maxPassword+1)} {
		if _, err := HashPassword(p); CodeOf(err) != Invalid {
			t.Errorf("%d characters: %v", len(p), err)
		}
	}
}

// oldHash is as HashPassword made them until 0.12.
func oldHash(p string) []byte {
	b := binary.BigEndian.AppendUint32(nil, 600_000)
	b = append(b, "sixteen of salt."...)
	h, _ := pbkdf2.Key(sha256.New, p, b[4:], 600_000, sha256.Size)
	return append(b, h...)
}

func TestPasswordForm(t *testing.T) {
	// Made by the reference implementation: argon2 somesalt -id -t 2 -k 65536 -p 1
	ref := []byte("$argon2id$v=19$m=65536,t=2,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc")
	if !isPassword(ref, "password") || isPassword(ref, "passwore") || !outdated(ref) {
		t.Error("another's hash isn't understood")
	}
	h, _ := HashPassword("correct horse")
	if !strings.HasPrefix(string(h), "$argon2id$v=19$m=65536,t=3,p=4$") || outdated(h) || outdated(nobody) {
		t.Errorf("a new one is %s", h)
	}
	old := oldHash("correct horse")
	if !isPassword(old, "correct horse") || isPassword(old, "correct horsf") || !outdated(old) {
		t.Error("one of 0.12 isn't understood")
	}
	for _, bad := range []string{"$argon2id$", "$argon2id$v=19$m=65536,t=0,p=4$c29tZXNhbHQ$aa", "$argon2id$v=19$m=65536,t=3,p=0$c29tZXNhbHQ$aa", "$argon2id$v=18$m=65536,t=3,p=4$c29tZXNhbHQ$aa", "$argon2i$v=19$m=65536,t=3,p=4$c29tZXNhbHQ$aa", "$argon2id$v=19$x$!$aa"} {
		if isPassword([]byte(bad), "correct horse") {
			t.Error("taken: ", bad)
		}
	}
}

// Who signs in with a hash of 0.12 gets one of today, once all masters know of
// that, and stays signed in elsewhere.
func TestPasswordRehash(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := uint64(0)
	do := func(op string, body any) *Error {
		t.Helper()
		n++
		res, err := s.Apply([]mlog.Entry{entry(n, op, body)})
		if err != nil {
			t.Fatal(err)
		}
		return res[0].(*Reply).Err
	}
	login := func(p string) (*User, *PutUser) {
		t.Helper()
		u, anew, err := s.Login(t.Context(), &QLogin{Name: "ann", Password: p})
		if err != nil {
			t.Fatal(err)
		}
		if u.Password != nil {
			t.Error("the hash is given to who signs in")
		}
		return u, anew
	}
	do("init", &Init{ChunkSize: 1 << 20})
	do("level", &SetLevel{rehashLevel - 1})
	if err := do("user-put", &PutUser{User: User{Key: "K", Name: "ann", Secret: []byte("s"), UI: UIRead, Password: oldHash("correct horse")}}); err != nil {
		t.Fatal(err)
	}
	was, anew := login("correct horse")
	if anew != nil {
		t.Fatal("hashed anew while a master may not know that")
	}
	do("level", &SetLevel{rehashLevel})
	if _, anew, err := s.Login(t.Context(), &QLogin{Name: "ann", Password: "wrong horse"}); CodeOf(err) != Denied || anew != nil {
		t.Fatal("a wrong password: ", err)
	}
	if _, anew = login("correct horse"); anew == nil {
		t.Fatal("not hashed anew")
	}
	if err := do("user-put", anew); err != nil {
		t.Fatal(err)
	}
	if err := do("user-put", anew); CodeOf(err) != Denied {
		t.Error("it takes the place of another than it was made for: ", err)
	}
	now, again := login("correct horse")
	if again != nil || now.Since != was.Since || now.UI != UIRead || now.Name != "ann" {
		t.Errorf("after that: %+v, before: %+v, again %v", now, was, again)
	}
	p, err := s.NewPassword(t.Context(), &NewUser{User: User{Key: "K"}, Was: "correct horse", Password: "battery staple"})
	if err != nil {
		t.Fatal(err)
	}
	if err := do("user-put", p); err != nil {
		t.Fatal(err)
	}
	if now, _ = login("battery staple"); now.Since == was.Since {
		t.Error("another password leaves them signed in elsewhere")
	}
}
