package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Webhook posts messages as JSON.
type Webhook struct {
	URL    string // as good as a secret: chats have one in it
	Secret string // signs what is sent, "" for no signature
	client *http.Client
}

// Headers of a signed message. The signature is of the time, a dot and the body.
const (
	HeaderTime      = "X-SennitFS-Time" // Unix seconds
	HeaderSignature = "X-SennitFS-Signature"
)

// NewWebhook trusts the authorities in roots, nil for the system's.
func NewWebhook(to, secret string, roots *x509.CertPool) (*Webhook, error) {
	u, err := url.Parse(to)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, errors.New("webhook_url isn't an address that begins with https:// or http://") // and not what it is
	}
	return &Webhook{URL: to, Secret: secret, client: &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, IdleConnTimeout: time.Minute},
		// Elsewhere isn't where it was to go.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (w *Webhook) Name() string { return "webhook" }

func (w *Webhook) Send(ctx context.Context, m *Message) error {
	body := m.JSON()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return Hide(err, w.URL)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "SennitFS")
	if w.Secret != "" {
		at := strconv.FormatInt(time.Now().Unix(), 10)
		req.Header.Set(HeaderTime, at)
		req.Header.Set(HeaderSignature, "sha256="+Sign(w.Secret, at, body))
	}
	r, err := w.client.Do(req)
	if err != nil {
		return Hide(err, w.URL, w.Secret)
	}
	defer r.Body.Close()
	io.Copy(io.Discard, io.LimitReader(r.Body, 64<<10)) // for the connection to be used again
	if r.StatusCode/100 != 2 {
		return fmt.Errorf("the webhook answered %d %s", r.StatusCode, http.StatusText(r.StatusCode))
	}
	return nil
}

// Sign is the signature of a message sent at a time.
func Sign(secret, at string, body []byte) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(at + "."))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}
