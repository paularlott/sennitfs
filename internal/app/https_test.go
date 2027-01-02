package app

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAuthority(t *testing.T) {
	secret := bytes.Repeat([]byte{7}, 32)
	a, err := newAuthority(secret)
	if err != nil {
		t.Fatal(err)
	}
	b, err := newAuthority(secret)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.cert.Raw, b.cert.Raw) {
		t.Error("two machines with the same key have different authorities")
	}
	other, err := newAuthority(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][]byte{make([]byte, 32), bytes.Repeat([]byte{255}, 32)} {
		if _, err := newAuthority(edge); err != nil {
			t.Error(err)
		}
	}

	// A client that trusts what one machine wrote reaches another.
	file := filepath.Join(t.TempDir(), authorityFile)
	if err := saveAuthorities(file, a.pem()); err != nil {
		t.Fatal(err)
	}
	pem, _ := os.ReadFile(file)
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatal("no certificate in the file")
	}
	get := func(by *authority, name string) error {
		conf, err := by.config([]string{"files.example", "127.0.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		s := httptest.NewUnstartedServer(http.NotFoundHandler())
		s.TLS = conf
		// StartTLS would put a certificate of its own first.
		s.Listener = tls.NewListener(s.Listener, conf)
		s.Start()
		defer s.Close()
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: name}}
		defer tr.CloseIdleConnections()
		r, err := (&http.Client{Transport: tr}).Get(strings.Replace(s.URL, "http:", "https:", 1))
		if err == nil {
			r.Body.Close()
		}
		return err
	}
	for _, name := range []string{"files.example", ""} {
		if err := get(b, name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	if get(b, "another.example") == nil {
		t.Error("good for a name it isn't for")
	}
	if get(other, "files.example") == nil {
		t.Error("another cluster's is trusted")
	}

	// It stays as it is, but not when the key is another.
	if err := saveAuthorities(file, other.pem()); err != nil {
		t.Fatal(err)
	}
	if now, _ := os.ReadFile(file); bytes.Equal(now, pem) {
		t.Error("the file still has the old authority")
	}
}

func TestCertificateRenewed(t *testing.T) {
	a, err := newAuthority(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	c, err := a.issue([]string{"x"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(c.Leaf.NotAfter); left < 364*24*time.Hour || left > 398*24*time.Hour {
		t.Error("good for", left)
	}
	conf, _ := a.config([]string{"x"})
	one, _ := conf.GetCertificate(nil)
	two, _ := conf.GetCertificate(nil)
	if one != two {
		t.Error("made anew for each connection")
	}
}

func TestCertNames(t *testing.T) {
	l := certNames([]string{"files.example"}, "10.0.0.1:9000", "10.0.0.1:7700")
	for _, n := range []string{"files.example", "10.0.0.1", "localhost", "127.0.0.1"} {
		if !slices.Contains(l, n) {
			t.Error(l, "is without", n)
		}
	}
	if l := certNames(nil, ":9000", "10.0.0.9:7700"); !slices.Contains(l, "10.0.0.9") || slices.Contains(l, "") {
		t.Error(l)
	}
}

func TestHTTPSSettings(t *testing.T) {
	for conf, want := range map[string]string{
		"[s3]\nlisten = \":1\"\ntls = true\n":                                       "",
		"[s3]\nlisten = \":1\"\ntls = true\ntls_names = [\"a.example\", \"::1\"]\n": "",
		"[ui]\nlisten = \":1\"\ntls = true\n":                                       "",
		"[metrics]\nlisten = \"127.0.0.1:1\"\ntls = true\n":                         "",
		"[ui]\nlisten = \":1\"\ntls_names = [\"a.example\"]\n":                      "",
		"[ui]\nlisten = \":1\"\ntls_cert = \"x\"\ntls_key = \"y\"\n":                "",
		"[ui]\nlisten = \":1\"\ntls = false\n":                                      "",
		"[ui]\nlisten = \":1\"\ntls = false\ntls_names = [\"a\"]\n":                 "is for tls = true",
		"[s3]\nlisten = \":1\"\ntls_cert = \"x\"\n":                                 "[s3]: tls_cert and tls_key go together",
		"[ui]\nlisten = \":1\"\ntls = true\ntls_cert = \"x\"\ntls_key = \"y\"\n":    "leave out either",
		"[s3]\nlisten = \":1\"\ntls_names = [\"a\"]\n":                              "is for tls = true",
		"[s3]\nlisten = \":1\"\ntls = true\ntls_names = [\"https://a.example\"]\n":  "neither a name nor",
		"[s3]\nlisten = \":1\"\ntls = true\ntls_names = [\"a.example:9000\"]\n":     "neither a name nor",
	} {
		_, err := load(t, write(t, conf))
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", conf, err)
		}
	}
}

// Only the web UI has HTTPS unless it is switched off.
func TestHTTPSByDefault(t *testing.T) {
	c, err := load(t, write(t, "[s3]\nlisten = \":1\"\n[ui]\nlisten = \":2\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	c.Data = t.TempDir()
	if x, err := c.tls(c.S3.https(), ":1"); x != nil || err != nil {
		t.Error("S3:", x, err)
	}
	if x, err := c.tls(c.UI.https(), ":2"); x == nil || err != nil {
		t.Error("the web UI:", x, err)
	}
	off := false
	c.UI.TLS = &off
	if x, err := c.tls(c.UI.https(), ":2"); x != nil || err != nil {
		t.Error("the web UI, switched off:", x, err)
	}
}
