package app

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// HTTPS without certificates from elsewhere, with tls = true, which is the
// default for the web UI. Each process makes
// its own when it starts, signed by an authority whose key follows from the
// cluster key. So that is the same everywhere and after each start, and it is
// enough to have clients trust it once. A process that has only a key of its own
// also has an authority of its own.

const (
	// certFor is for how long a certificate is good. Browsers and macOS take none
	// that is for much more than a year.
	certFor = 365 * 24 * time.Hour
	// renewAt is how long before its end it is made anew, while running.
	renewAt = 30 * 24 * time.Hour
	// authorityFile is what clients are to trust, in the data folder.
	authorityFile = "https-authority.pem"
)

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// newAuthority always makes the same from the same secret of 32 bytes.
func newAuthority(secret []byte) (*authority, error) {
	// A number from 1 to N-1. That one comes out is more likely than another
	// by about 1 in 2^32 at most, which is nothing anybody could use.
	d := new(big.Int).SetBytes(secret)
	n := new(big.Int).Sub(elliptic.P256().Params().N, big.NewInt(1))
	d.Add(d.Mod(d, n), big.NewInt(1))
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d.FillBytes(make([]byte, 32)))
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "SennitFS cluster", Organization: []string{"SennitFS"}},
		NotBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2056, 1, 1, 0, 0, 0, 0, time.UTC),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign}
	// Without anything random the signature is the same each time as well.
	der, err := x509.CreateCertificate(nil, t, t, key.Public(), key)
	if err != nil {
		return nil, err
	}
	a := &authority{key: key}
	a.cert, err = x509.ParseCertificate(der)
	return a, err
}

// issue makes a certificate for names and addresses.
func (a *authority) issue(names []string, now time.Time) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: names[0]}, NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(certFor),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			t.IPAddresses = append(t.IPAddresses, ip)
		} else {
			t.DNSNames = append(t.DNSNames, n)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, t, a.cert, key.Public(), a.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	return &tls.Certificate{Certificate: [][]byte{der, a.cert.Raw}, PrivateKey: key, Leaf: leaf}, err
}

// config is for a server with a certificate that is renewed in time.
func (a *authority) config(names []string) (*tls.Config, error) {
	cur, err := a.issue(names, time.Now())
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		if now := time.Now(); now.Add(renewAt).After(cur.Leaf.NotAfter) {
			next, err := a.issue(names, now)
			if err != nil {
				return nil, err
			}
			cur = next
		}
		return cur, nil
	}}, nil
}

func (a *authority) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.cert.Raw})
}

// saveAuthorities writes what clients are to trust, unless that is there.
func saveAuthorities(path string, b []byte) error {
	if was, err := os.ReadFile(path); err == nil && bytes.Equal(was, b) {
		return nil
	}
	return os.WriteFile(path, b, 0o644)
}

// certNames are those a server is reached by, as far as can be known here: what is
// configured, the addresses it listens on, and the machine's name.
func certNames(more []string, listen, advertise string) []string {
	l := slices.Clone(more)
	h, _, _ := net.SplitHostPort(listen)
	if ip := net.ParseIP(h); h == "" || ip != nil && ip.IsUnspecified() {
		all, _ := net.InterfaceAddrs()
		for _, a := range all {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLinkLocalUnicast() {
				l = append(l, n.IP.String())
			}
		}
		if h, _, _ = net.SplitHostPort(advertise); h != "" {
			l = append(l, h)
		}
	} else {
		l = append(l, h)
	}
	if n, err := os.Hostname(); err == nil && n != "" {
		l = append(l, strings.ToLower(n))
	}
	l = append(l, "localhost", "127.0.0.1", "::1")
	var out []string
	for _, n := range l {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// TLSConfig is how a server for clients does HTTPS, or not. The sections of the
// configuration have the same settings.
type TLSConfig struct {
	TLS             bool
	TLSNames        []string
	TLSCert, TLSKey string
}

func (x *S3Config) https() *TLSConfig {
	if x == nil {
		return nil
	}
	return &TLSConfig{x.TLS, x.TLSNames, x.TLSCert, x.TLSKey}
}

// https is on for the web UI unless it is switched off: people type their
// passwords there.
func (x *UIConfig) https() *TLSConfig {
	if x == nil {
		return nil
	}
	on := x.TLSCert == "" && x.TLSKey == ""
	if x.TLS != nil {
		on = *x.TLS
	}
	return &TLSConfig{on, x.TLSNames, x.TLSCert, x.TLSKey}
}

func (x *MetricsConfig) https() *TLSConfig {
	if x == nil {
		return nil
	}
	return &TLSConfig{x.TLS, x.TLSNames, x.TLSCert, x.TLSKey}
}

// tls returns the settings of a server that listens there, nil for plain HTTP.
func (c *Config) tls(t *TLSConfig, listen string) (*tls.Config, error) {
	switch {
	case t.TLSCert != "":
		p, err := tls.LoadX509KeyPair(c.file(t.TLSCert), c.file(t.TLSKey))
		if err != nil {
			return nil, err
		}
		return &tls.Config{Certificates: []tls.Certificate{p}, MinVersion: tls.VersionTLS12}, nil
	case t.TLS:
		// While the cluster key is being changed it is still the old one's, and the
		// file has both, so that clients can be told of the new one before.
		secrets := [][]byte{c.part.Derive("https authority")}
		if c.keys != nil {
			secrets = nil
			for _, k := range c.keys {
				secrets = append(secrets, k.Derive("https authority"))
			}
		}
		var a *authority
		var all []byte
		for _, x := range secrets {
			var err error
			if a, err = newAuthority(x); err != nil {
				return nil, err
			}
			all = append(all, a.pem()...)
		}
		if err := saveAuthorities(filepath.Join(c.Data, authorityFile), all); err != nil {
			return nil, err
		}
		return a.config(certNames(t.TLSNames, listen, or(c.Advertise, c.Listen)))
	}
	return nil, nil
}

func (t *TLSConfig) check(what string) error {
	switch {
	case (t.TLSCert == "") != (t.TLSKey == ""):
		return errors.New("[" + what + "]: tls_cert and tls_key go together")
	case t.TLS && t.TLSCert != "":
		return errors.New("[" + what + "]: tls = true makes a certificate, so leave out either that or tls_cert and tls_key")
	case !t.TLS && len(t.TLSNames) > 0:
		return errors.New("[" + what + "]: tls_names is for tls = true")
	}
	for _, n := range t.TLSNames {
		if n == "" || strings.ContainsAny(n, ":/ ") && net.ParseIP(n) == nil {
			return fmt.Errorf("[%s]: tls_names has %q, which is neither a name nor an address", what, n)
		}
	}
	return nil
}
