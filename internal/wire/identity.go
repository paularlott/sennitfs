package wire

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
)

// Who is at the other end of a connection. Each part shows two certificates:
//
//   - The second was signed by the cluster's authority, a key made from the
//     cluster key. It has the part's name and roles, is made once and is in the
//     part's key file, or is made at each start by who holds the cluster key.
//     While the cluster key is being changed there is one more, signed by the
//     other key's authority, which says the same.
//   - The first is made at each start by the part itself, for the same key as the
//     second. It has the version of the program that runs, which the authority
//     can't know. TLS sees to it that the part holds the private key.
//
// So both sides see the other's version, name and roles with the handshake,
// before anything is asked.

// Role is what a key is for.
type Role string

const (
	RoleChunks Role = "chunks"
	RoleS3     Role = "s3"
	RoleNFS    Role = "nfs"
	RoleUI     Role = "ui"
	RoleMount  Role = "mount"
	RoleAdmin  Role = "admin" // the command line

	// roleCluster is that of who holds the cluster key: a master, or a part that
	// was given that key. No key is made for it.
	roleCluster Role = "cluster"
)

// Roles are those that a key can be made for.
var Roles = []Role{RoleChunks, RoleS3, RoleNFS, RoleUI, RoleMount, RoleAdmin}

// Identity is what a certificate says of its holder.
type Identity struct {
	ID      string // of the key, "" for the cluster key
	Name    string
	Roles   []Role
	Cluster bool // holds the cluster key, and may do anything
	Version string

	certs   [][]byte     // from authorities
	checked atomic.Int64 // see PartKey.believes
}

func (i *Identity) Is(r Role) bool { return slices.Contains(i.Roles, r) }

func (i *Identity) String() string {
	if i == nil {
		return "nobody"
	}
	if i.Cluster {
		return "a holder of the cluster key"
	}
	return fmt.Sprintf("the key %q (%s)", i.Name, JoinRoles(i.Roles))
}

// JoinRoles writes roles with commas between them.
func JoinRoles(l []Role) string {
	var s []string
	for _, r := range l {
		s = append(s, string(r))
	}
	return strings.Join(s, ",")
}

// KeyID is what a key is known by: it follows from the public key, so there can't
// be two with the same.
func KeyID(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:16])
}

// CheckKey says whether a key can have this name and these roles.
func CheckKey(name string, roles []Role) error {
	if name == "" || len(name) > 64 || strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.')
	}) {
		return fmt.Errorf("%q can't be a key's name: at most 64 letters, digits, dots, dashes and underscores", name)
	}
	if len(roles) == 0 {
		return errors.New("a key needs a role")
	}
	for n, r := range roles {
		if !slices.Contains(Roles, r) {
			return fmt.Errorf("there is no role %q, only %s", r, JoinRoles(Roles))
		}
		if slices.Contains(roles[:n], r) {
			return fmt.Errorf("the role %s is there twice", r)
		}
	}
	return nil
}

func (k ClusterKey) authority() ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(k.Derive("authority"))
}

// Sign makes the certificate for a part's key. It returns the authority's public
// key with it, by which the part knows the others.
func (k ClusterKey) Sign(pub ed25519.PublicKey, name string, roles []Role) (cert, authority []byte, err error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, nil, errors.New("that isn't a public key")
	}
	if err := CheckKey(name, roles); err != nil {
		return nil, nil, err
	}
	return k.sign(pub, name, roles)
}

func (k ClusterKey) sign(pub ed25519.PublicKey, name string, roles []Role) (cert, authority []byte, err error) {
	id := sha256.Sum256(pub)
	t := &x509.Certificate{SerialNumber: new(big.Int).SetBytes(id[:16]), Subject: pkix.Name{CommonName: name}, NotBefore: time.Unix(0, 0), NotAfter: never}
	for _, r := range roles {
		t.Subject.OrganizationalUnit = append(t.Subject.OrganizationalUnit, string(r))
	}
	by := k.authority()
	parent := &x509.Certificate{Subject: pkix.Name{CommonName: serverName + " authority"}}
	if cert, err = x509.CreateCertificate(rand.Reader, t, parent, pub, by); err != nil {
		return nil, nil, err
	}
	authority, err = x509.MarshalPKIXPublicKey(by.Public())
	return cert, authority, err
}

var never = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)

// PartKey is what one part shows the others: a private key, and what the
// authority says of it.
type PartKey struct {
	ID    string
	Name  string
	Roles []Role

	priv    ed25519.PrivateKey
	trust   atomic.Pointer[trust]
	changes atomic.Int64 // of trust
	stale   atomic.Bool
}

// Is says whether it has a role.
func (k *PartKey) Is(r Role) bool { return slices.Contains(k.Roles, r) }

// Part returns the key of a part that holds this cluster key alone.
func (k ClusterKey) Part() (*PartKey, error) { return Ring{k}.Part() }

// NewPartKey puts together a new private key and what Ring.Sign gave for it.
func NewPartKey(priv ed25519.PrivateKey, m *meta.KeyMade) (*PartKey, error) {
	t, err := trustOf(m)
	if err != nil {
		return nil, err
	}
	return newPartKey(priv, t)
}

func newPartKey(priv ed25519.PrivateKey, t trust) (*PartKey, error) {
	if len(t.certs) == 0 || len(t.certs) != len(t.authorities) {
		return nil, errors.New("the key isn't whole")
	}
	k := &PartKey{priv: priv}
	for n, cert := range t.certs {
		c, err := x509.ParseCertificate(cert)
		if err != nil {
			return nil, err
		}
		i, err := signed(c, priv.Public().(ed25519.PublicKey), t.authorities[n])
		if err != nil {
			return nil, err
		}
		if n > 0 && (i.Name != k.Name || !slices.Equal(i.Roles, k.Roles)) {
			return nil, errors.New("its certificates contradict each other")
		}
		k.ID, k.Name, k.Roles = i.ID, i.Name, i.Roles
	}
	k.trust.Store(&t)
	return k, nil
}

// signed returns what a certificate says, if it is the authority's and for pub.
func signed(c *x509.Certificate, pub, authority ed25519.PublicKey) (*Identity, error) {
	by := &x509.Certificate{PublicKey: authority, PublicKeyAlgorithm: x509.Ed25519}
	if err := by.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature); err != nil {
		return nil, errors.New("its certificate isn't from this cluster's authority: it has the key of another cluster")
	}
	if p, ok := c.PublicKey.(ed25519.PublicKey); !ok || !p.Equal(pub) {
		return nil, errors.New("its certificate is for another key")
	}
	return identity(c), nil
}

// identity reads a certificate that was checked.
func identity(c *x509.Certificate) *Identity {
	i := &Identity{Name: c.Subject.CommonName}
	for _, r := range c.Subject.OrganizationalUnit {
		i.Roles = append(i.Roles, Role(r))
	}
	if i.Cluster = i.Is(roleCluster); !i.Cluster {
		i.ID = KeyID(c.PublicKey.(ed25519.PublicKey))
	}
	return i
}

// peer checks the other side of a connection.
func (k *PartKey) peer(cs tls.ConnectionState) (*Identity, error) {
	l := cs.PeerCertificates
	if len(l) == 0 {
		return nil, errors.New("the other side has no certificate")
	}
	// First, as of another version nothing else has to be as it is here.
	if v := l[0].Subject.SerialNumber; !version.Works(v) {
		return nil, version.Refusal(v)
	}
	pub, ok := l[0].PublicKey.(ed25519.PublicKey)
	if !ok || len(l) < 2 || len(l) > 3 {
		return nil, errors.New("the other side has no certificate from a cluster's authority")
	}
	i, err := k.shown(l[1:], pub)
	if err != nil {
		return nil, fmt.Errorf("the other side: %w", err)
	}
	i.Version = l[0].Subject.SerialNumber
	return i, nil
}

// TLS returns the settings for both sides. Neither names nor other authorities
// matter.
func (k *PartKey) TLS() (server, client *tls.Config, err error) { return k.tls(version.Version) }

func (k *PartKey) tls(ver string) (server, client *tls.Config, err error) {
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: serverName, SerialNumber: ver}, DNSNames: []string{serverName},
		NotBefore: time.Unix(0, 0), NotAfter: never,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, t, t, k.priv.Public(), k.priv)
	if err != nil {
		return nil, nil, err
	}
	own := func() *tls.Certificate {
		return &tls.Certificate{Certificate: append([][]byte{der}, k.trust.Load().certs...), PrivateKey: k.priv}
	}
	base := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{protoHTTP},
		GetCertificate:       func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return own(), nil },
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return own(), nil }}
	server = base.Clone()
	server.ClientAuth = tls.RequireAnyClientCert
	server.NextProtos = []string{protoMux, protoHTTP}
	server.VerifyConnection = func(cs tls.ConnectionState) error { _, err := k.peer(cs); return err }
	client = base.Clone()
	client.ServerName = serverName
	client.InsecureSkipVerify = true // VerifyConnection checks the certificates itself
	client.ClientSessionCache = &sessions{key: k}
	// Whoever has a key of some part mustn't be taken for a master or a chunk
	// server. Which of the two it has to be depends on what is asked: see Caller.
	client.VerifyConnection = func(cs tls.ConnectionState) error {
		i, err := k.peer(cs)
		if err == nil && !i.Cluster && !i.Is(RoleChunks) {
			err = fmt.Errorf("%s answers, which is neither a master nor a chunk server", i)
		}
		return err
	}
	return server, client, nil
}

// TLS is that of a part with the cluster key.
func (k ClusterKey) TLS() (server, client *tls.Config, err error) { return Ring{k}.TLS() }

func (k ClusterKey) tls(ver string) (server, client *tls.Config, err error) {
	p, err := k.Part()
	if err != nil {
		return nil, nil, err
	}
	return p.tls(ver)
}

// Derive makes a secret for one purpose of this part alone.
func (k *PartKey) Derive(purpose string) []byte {
	b, err := hkdf.Key(sha256.New, k.priv.Seed(), nil, "sennit part 1 "+purpose, 32)
	if err != nil {
		panic(err)
	}
	return b
}

const (
	pemKey       = "PRIVATE KEY"
	pemCert      = "CERTIFICATE"
	pemAuthority = "SENNIT AUTHORITY"
)

// File is what is written in a key file.
func (k *PartKey) File() ([]byte, error) {
	priv, err := x509.MarshalPKCS8PrivateKey(k.priv)
	if err != nil {
		return nil, err
	}
	b := fmt.Appendf(nil, "# SennitFS key %q for: %s\n# Whoever has this file can do what the key may, until \"sennit key revoke %s\".\n", k.Name, JoinRoles(k.Roles), k.Name)
	add := func(kind string, x []byte) { b = append(b, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: x})...) }
	add(pemKey, priv)
	t := k.trust.Load()
	for n, cert := range t.certs {
		authority, err := x509.MarshalPKIXPublicKey(t.authorities[n])
		if err != nil {
			return nil, err
		}
		add(pemCert, cert)
		add(pemAuthority, authority)
	}
	return b, nil
}

// tokenStart is what a key in one line starts with, and tokenTwo one that has the
// certificates of two authorities: the first of them and its length come before
// what else there would be.
const (
	tokenStart = "sennit-token-1."
	tokenTwo   = "sennit-token-2."
)

// Token is the same as File in one line, to be copied and pasted.
func (k *PartKey) Token() string {
	t := k.trust.Load()
	b, start := k.priv.Seed(), tokenStart
	for n := range t.certs[1:] {
		start = tokenTwo
		b = append(binary.BigEndian.AppendUint16(append(b, t.authorities[n]...), uint16(len(t.certs[n]))), t.certs[n]...)
	}
	last := len(t.certs) - 1
	return start + base64.RawURLEncoding.EncodeToString(slices.Concat(b, t.authorities[last], t.certs[last]))
}

func parseToken(s string, two bool) (*PartKey, error) {
	broken := errors.New("the token isn't whole")
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) <= ed25519.SeedSize+ed25519.PublicKeySize {
		return nil, broken
	}
	priv, b := ed25519.NewKeyFromSeed(b[:ed25519.SeedSize]), b[ed25519.SeedSize:]
	var t trust
	if two {
		a, rest := b[:ed25519.PublicKeySize], b[ed25519.PublicKeySize:]
		if len(rest) < 2 {
			return nil, broken
		}
		n := int(binary.BigEndian.Uint16(rest))
		if rest = rest[2:]; len(rest) <= n+ed25519.PublicKeySize {
			return nil, broken
		}
		t.authorities, t.certs, b = append(t.authorities, a), append(t.certs, rest[:n]), rest[n:]
	}
	t.authorities, t.certs = append(t.authorities, b[:ed25519.PublicKeySize]), append(t.certs, b[ed25519.PublicKeySize:])
	return newPartKey(priv, t)
}

// IsToken says whether a key file has a key in one line.
func IsToken(b []byte) bool {
	s := strings.TrimSpace(string(b))
	return strings.HasPrefix(s, tokenStart) || strings.HasPrefix(s, tokenTwo)
}

// ParsePartKey reads a key file, which has what File or Token gave.
func ParsePartKey(b []byte) (*PartKey, error) {
	if s, ok := strings.CutPrefix(strings.TrimSpace(string(b)), tokenStart); ok {
		return parseToken(s, false)
	}
	if s, ok := strings.CutPrefix(strings.TrimSpace(string(b)), tokenTwo); ok {
		return parseToken(s, true)
	}
	if _, err := ParseRing(string(b)); err == nil {
		return nil, errors.New("this is a cluster key, not that of a part: it belongs in cluster_key_file")
	}
	got := map[string][][]byte{}
	for rest := bytes.TrimSpace(b); len(rest) > 0; {
		var x *pem.Block
		if x, rest = pem.Decode(rest); x == nil {
			break
		}
		got[x.Type] = append(got[x.Type], x.Bytes)
	}
	if n := len(got[pemCert]); len(got[pemKey]) != 1 || n == 0 || n > 2 || n != len(got[pemAuthority]) {
		return nil, errors.New("this isn't a key made by \"sennit key create\"")
	}
	p, err := x509.ParsePKCS8PrivateKey(got[pemKey][0])
	if err != nil {
		return nil, err
	}
	priv, ok := p.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("the key is of another kind")
	}
	m := &meta.KeyMade{Cert: got[pemCert][0], Authority: got[pemAuthority][0]}
	if len(got[pemCert]) > 1 {
		m.Old = &meta.KeyMade{Cert: got[pemCert][1], Authority: got[pemAuthority][1]}
	}
	return NewPartKey(priv, m)
}

type whoKey struct{}

// Who asks, as its certificate says, in a request that came to Serve. It is nil
// anywhere else, and nobody may do anything.
func Who(ctx context.Context) *Identity {
	i, _ := ctx.Value(whoKey{}).(*Identity)
	return i
}

// As is for tests: it makes requests come from somebody.
func As(ctx context.Context, i *Identity) context.Context { return context.WithValue(ctx, whoKey{}, i) }

// peerOf is who is at the other end of a connection whose handshake succeeded,
// and so was checked.
func peerOf(cs *tls.ConnectionState) *Identity {
	if cs == nil || !cs.HandshakeComplete || len(cs.PeerCertificates) < 2 {
		return nil
	}
	i := identity(cs.PeerCertificates[1])
	i.Version = cs.PeerCertificates[0].Subject.SerialNumber
	for _, c := range cs.PeerCertificates[1:] { // which all say the same: see PartKey.shown
		i.certs = append(i.certs, c.Raw)
	}
	return i
}

// NewKey makes a key for a part. The private key is made here and goes nowhere: do
// makes the command "key-new" of what the masters are to know.
func NewKey(ctx context.Context, n *meta.NewKey, do Doer) (*PartKey, error) {
	return newKey(func(pub []byte, made *meta.KeyMade) error {
		n.Public = pub
		return do(ctx, "key-new", n, made)
	})
}

// NewToken does so for the token of a user, and ends the one the user has.
func NewToken(ctx context.Context, user string, do Doer) (*PartKey, error) {
	return newKey(func(pub []byte, made *meta.KeyMade) error {
		return do(ctx, "token-new", &meta.NewToken{User: user, Public: pub}, made)
	})
}

// Doer sends the masters a command.
type Doer func(ctx context.Context, op string, body, out any) error

func newKey(ask func(pub []byte, made *meta.KeyMade) error) (*PartKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	var made meta.KeyMade
	if err := ask(pub, &made); err != nil {
		return nil, err
	}
	return NewPartKey(priv, &made)
}
