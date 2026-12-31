package wire

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
)

// How a cluster gets another cluster key while it runs: see "Another cluster key"
// in docs/design.md.

// Ring is the cluster key, and after it the one before while that is being
// replaced.
type Ring []ClusterKey

// ParseRing reads what a cluster_key_file has: one key, or the new one and below
// it the old one.
func ParseRing(s string) (r Ring, err error) {
	l := strings.Fields(s)
	if len(l) == 0 {
		l = []string{""}
	}
	if len(l) > 2 {
		return nil, errors.New("there are more than two cluster keys: only the new one and below it the one before can be there")
	}
	for _, x := range l {
		k, err := ParseClusterKey(x)
		if err != nil {
			return nil, err
		}
		if slices.Contains(r, k) {
			return nil, errors.New("the same cluster key is there twice")
		}
		r = append(r, k)
	}
	return r, nil
}

func (r Ring) String() string {
	var b strings.Builder
	for _, k := range r {
		b.WriteString(k.String() + "\n")
	}
	return b.String()
}

// Old is the key that is being replaced, or else the only one.
func (r Ring) Old() ClusterKey { return r[len(r)-1] }

// IDs are what the keys are known by, which says nothing about them.
func (r Ring) IDs() (l []string) {
	for _, k := range r {
		l = append(l, k.ID())
	}
	return l
}

// ID is what a cluster key is known by: it follows from the public key of its
// authority.
func (k ClusterKey) ID() string { return authorityID(k.authority().Public().(ed25519.PublicKey)) }

func authorityID(pub ed25519.PublicKey) string {
	h := sha256.Sum256(append([]byte("sennit authority "), pub...))
	return hex.EncodeToString(h[:6])
}

// Part returns the key of a part that holds the cluster key. While there are two,
// it is signed with both, so that others know it whichever they have.
func (r Ring) Part() (*PartKey, error) {
	priv := ed25519.NewKeyFromSeed(r[0].Derive("tls"))
	var t trust
	for _, k := range r {
		cert, _, err := k.sign(priv.Public().(ed25519.PublicKey), "", []Role{roleCluster})
		if err != nil {
			return nil, err
		}
		t.certs, t.authorities = append(t.certs, cert), append(t.authorities, k.authority().Public().(ed25519.PublicKey))
	}
	return newPartKey(priv, t)
}

// TLS is that of a part with the cluster key.
func (r Ring) TLS() (server, client *tls.Config, err error) {
	p, err := r.Part()
	if err != nil {
		return nil, nil, err
	}
	return p.TLS()
}

// Sign makes the certificates for a part's key, one with each cluster key.
func (r Ring) Sign(pub ed25519.PublicKey, name string, roles []Role) (m meta.KeyMade, err error) {
	for n, k := range r {
		cert, authority, err := k.Sign(pub, name, roles)
		if err != nil {
			return m, err
		}
		if n == 0 {
			m.Cert, m.Authority = cert, authority
		} else {
			m.Old = &meta.KeyMade{Cert: cert, Authority: authority}
		}
	}
	return m, nil
}

// trust is what a part shows of itself, and whom it believes. The newest is
// first in both, and each certificate is from the authority at the same place.
type trust struct {
	certs       [][]byte
	authorities []ed25519.PublicKey
}

func (t *trust) ids() (l []string) {
	for _, a := range t.authorities {
		l = append(l, authorityID(a))
	}
	return l
}

func (t *trust) same(o *trust) bool {
	return slices.EqualFunc(t.authorities, o.authorities, func(a, b ed25519.PublicKey) bool { return a.Equal(b) })
}

func trustOf(m *meta.KeyMade) (t trust, err error) {
	for ; m != nil; m = m.Old {
		a, err := x509.ParsePKIXPublicKey(m.Authority)
		if err != nil {
			return t, err
		}
		pub, ok := a.(ed25519.PublicKey)
		if !ok {
			return t, errors.New("the authority has another kind of key")
		}
		if t.certs, t.authorities = append(t.certs, m.Cert), append(t.authorities, pub); len(t.certs) > 2 {
			return t, errors.New("there are more than two authorities")
		}
	}
	return t, nil
}

type (
	// Renew asks the active master for what a part needs to go on with after the
	// cluster key was changed. /master/renew -> Renewed
	Renew struct {
		Public []byte   // of the part's key
		Has    []string // ids of the authorities it believes, the newest first
		Failed string   // why it couldn't write that to its key file, if so
	}
	// Renewed has the certificates by all cluster keys there are, and that these
	// are the ones, signed with each of them. It is empty if the part has them.
	Renewed struct {
		Made   *meta.KeyMade
		Proofs [][]byte
	}
)

func proofText(t *trust, id string) []byte {
	b := []byte("sennit authorities 1\n" + id + "\n")
	for _, a := range t.authorities {
		b = append(b, a...)
	}
	return b
}

// Renew answers a part that is in the masters' records.
func (r Ring) Renew(q *Renew, k *meta.Key) (*Renewed, error) {
	if KeyID(q.Public) != k.ID {
		return nil, denied("the public key isn't that of the key " + k.Name)
	}
	if slices.Equal(q.Has, r.IDs()) {
		return &Renewed{}, nil
	}
	var roles []Role
	for _, x := range k.Roles {
		roles = append(roles, Role(x))
	}
	made, err := r.Sign(q.Public, k.Name, roles)
	if err != nil {
		return nil, err
	}
	t, err := trustOf(&made)
	if err != nil {
		return nil, err
	}
	a := &Renewed{Made: &made}
	for _, key := range r {
		a.Proofs = append(a.Proofs, ed25519.Sign(key.authority(), proofText(&t, k.ID)))
	}
	return a, nil
}

// Renewal is what the part asks with.
func (k *PartKey) Renewal() *Renew {
	return &Renew{Public: k.priv.Public().(ed25519.PublicKey), Has: k.trust.Load().ids()}
}

// Take goes on with what a master answered. It says whether that is anything new.
//
// Who has the old key can pose as a master as long as that is believed. So nobody
// is believed who isn't vouched for by the newest that is known, and what follows
// after that one can only be what was known already: an answer from before can't
// bring back an old key.
func (k *PartKey) Take(a *Renewed) (bool, error) {
	if a.Made == nil {
		return false, nil
	}
	t, err := trustOf(a.Made)
	if err != nil {
		return false, err
	}
	if len(a.Proofs) != len(t.authorities) {
		return false, errors.New("the new cluster key isn't vouched for")
	}
	text := proofText(&t, k.ID)
	for n, by := range t.authorities {
		if !ed25519.Verify(by, text, a.Proofs[n]) {
			return false, errors.New("the new cluster key isn't vouched for")
		}
	}
	now := k.trust.Load()
	at := slices.IndexFunc(t.authorities, func(a ed25519.PublicKey) bool { return a.Equal(now.authorities[0]) })
	if at < 0 {
		return false, errors.New("the masters don't have the cluster key any more that this key knows as the newest")
	}
	for _, x := range t.authorities[at:] {
		if !slices.ContainsFunc(now.authorities, func(a ed25519.PublicKey) bool { return a.Equal(x) }) {
			return false, errors.New("a cluster key from before the one that is known isn't taken")
		}
	}
	n, err := newPartKey(k.priv, t)
	if err != nil {
		return false, err
	}
	if n.ID != k.ID || n.Name != k.Name || !slices.Equal(n.Roles, k.Roles) {
		return false, errors.New("the new certificate is for another key")
	}
	if now.same(&t) {
		return false, nil
	}
	k.trust.Store(&t)
	k.changes.Add(1)
	return true, nil
}

// Known says by its ids which cluster keys' parts this one believes.
func (k *PartKey) Known() []string { return k.trust.Load().ids() }

// Stale says whether the other side of some connection had other certificates than
// this one, as when the cluster key is being changed.
func (k *PartKey) Stale() bool { return k.stale.Load() }

// Settled says that this was looked into.
func (k *PartKey) Settled() { k.stale.Store(false) }

// believes says whether somebody who was let in still would be. Certificates are
// checked with the handshake, and connections last longer than an old key may.
func (k *PartKey) believes(i *Identity) bool {
	at := k.changes.Load()
	if at == 0 || i.checked.Load() == at+1 {
		return true
	}
	t := k.trust.Load()
	for _, raw := range i.certs {
		c, err := x509.ParseCertificate(raw)
		if err != nil {
			continue
		}
		pub, ok := c.PublicKey.(ed25519.PublicKey)
		if !ok {
			continue
		}
		for _, a := range t.authorities {
			if _, err := signed(c, pub, a); err == nil {
				i.checked.Store(at + 1)
				return true
			}
		}
	}
	return false
}

// shown checks the certificates that the other side has from authorities: one has
// to be from one that is believed, and all have to say the same.
func (k *PartKey) shown(l []*x509.Certificate, pub ed25519.PublicKey) (*Identity, error) {
	t := k.trust.Load()
	var who *Identity
	var err error
	by := 0
	for _, c := range l {
		for _, a := range t.authorities {
			i, e := signed(c, pub, a)
			if e == nil {
				who = i
				by++
				break
			}
			err = e
		}
	}
	if who == nil {
		return nil, err
	}
	for _, c := range l {
		if p, ok := c.PublicKey.(ed25519.PublicKey); !ok || !p.Equal(pub) || !bytes.Equal(c.RawSubject, l[0].RawSubject) {
			return nil, errors.New("its certificates contradict each other")
		}
	}
	if who.Cluster && (by < len(l) || len(l) < len(t.authorities)) {
		k.stale.Store(true)
	}
	return who, nil
}
