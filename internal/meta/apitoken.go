package meta

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
)

// apiTokenPrefix is so that people, and programs that look for leaked secrets,
// see what it is.
const apiTokenPrefix = "sennit_"

// NewAPIToken makes a token for the API, which nobody can guess.
func NewAPIToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return apiTokenPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// HashAPIToken is what is kept of a token. As tokens are long and random, unlike
// passwords, one round is enough.
func HashAPIToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// HasAPIToken says whether the user may use the API and a token with this hash is
// theirs.
func (u *User) HasAPIToken(hash []byte) bool {
	return u.API && u.UI != "" && len(u.APIToken) > 0 && subtle.ConstantTimeCompare(u.APIToken, hash) == 1
}
