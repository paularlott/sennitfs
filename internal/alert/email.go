package alert

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

// How the connection to a mail server is encrypted.
const (
	StartTLS = "starttls" // it begins in the clear. Without the server's offer nothing is sent
	TLS      = "tls"      // from the start
	NoTLS    = "off"
)

// Email sends messages by SMTP.
type Email struct {
	Server         string // host:port
	Security       string // StartTLS, TLS or NoTLS
	User, Password string
	From           string
	To             []string
	Roots          *x509.CertPool // nil for the system's
}

// Check says what is wrong with the settings.
func (e *Email) Check() error {
	host, _, err := net.SplitHostPort(e.Server)
	if err != nil || host == "" {
		return errors.New("smtp_server has to be host:port")
	}
	if len(e.To) == 0 {
		return errors.New("email_to is missing")
	}
	for _, a := range append([]string{e.From}, e.To...) {
		if _, err := mail.ParseAddress(a); err != nil {
			return fmt.Errorf("%q isn't an email address", a)
		}
	}
	switch e.Security {
	case StartTLS, TLS:
	case NoTLS:
		if e.User != "" && !local(host) {
			return errors.New("smtp_security is off: a password isn't sent like that, but to this machine")
		}
	default:
		return fmt.Errorf("smtp_security is %q, but can only be starttls, tls or off", e.Security)
	}
	if e.User == "" && e.Password != "" || e.User != "" && e.Password == "" {
		return errors.New("smtp_user and its password go together")
	}
	return nil
}

func local(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func (e *Email) Name() string { return "email" }

func (e *Email) Send(ctx context.Context, m *Message) error {
	if err := e.send(ctx, m); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("the mail server took too long: %w", ctx.Err())
		}
		return Hide(err, e.Password, base64.StdEncoding.EncodeToString([]byte(e.Password)))
	}
	return nil
}

func (e *Email) send(ctx context.Context, m *Message) error {
	host, _, err := net.SplitHostPort(e.Server)
	if err != nil {
		return err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", e.Server)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Whatever the server does, it ends with ctx.
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	conf := &tls.Config{ServerName: host, RootCAs: e.Roots, MinVersion: tls.VersionTLS12}
	if e.Security == TLS {
		conn = tls.Client(conn, conf)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	if e.Security == StartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("the mail server doesn't offer STARTTLS, so nothing was sent")
		}
		if err := c.StartTLS(conf); err != nil {
			return err
		}
	}
	if e.User != "" {
		ok, offers := c.Extension("AUTH")
		if !ok {
			return errors.New("the mail server takes no user and password")
		}
		var a smtp.Auth = smtp.PlainAuth("", e.User, e.Password, host)
		if l := strings.Fields(offers); !has(l, "PLAIN") && has(l, "LOGIN") {
			a = &login{e.User, e.Password, 0}
		}
		if err := c.Auth(a); err != nil {
			return fmt.Errorf("signing in to the mail server: %w", err)
		}
	}
	from, err := mail.ParseAddress(e.From)
	if err != nil {
		return err
	}
	if err := c.Mail(from.Address); err != nil {
		return err
	}
	var to []string
	for _, x := range e.To {
		a, err := mail.ParseAddress(x)
		if err != nil {
			return err
		}
		if err := c.Rcpt(a.Address); err != nil {
			return fmt.Errorf("%s: %w", a.Address, err)
		}
		to = append(to, a.String())
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(letter(from, to, m)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	c.Quit() // it was taken, whatever comes now
	return nil
}

func has(l []string, s string) bool {
	for _, x := range l {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func letter(from *mail.Address, to []string, m *Message) []byte {
	var b bytes.Buffer
	_, domain, _ := strings.Cut(from.Address, "@")
	for _, h := range [][2]string{
		{"From", from.String()},
		{"To", strings.Join(to, ", ")},
		{"Subject", mime.QEncoding.Encode("utf-8", strings.TrimSuffix(clean(m.Subject()), "."))},
		{"Date", time.Unix(0, m.At).Format(time.RFC1123Z)},
		{"Message-ID", "<" + rand.Text() + "@" + domain + ">"},
		{"Auto-Submitted", "auto-generated"}, // nobody's holiday note answers it
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"},
		{"Content-Transfer-Encoding", "quoted-printable"},
	} {
		fmt.Fprintf(&b, "%s: %s\r\n", h[0], h[1])
	}
	b.WriteString("\r\n")
	q := quotedprintable.NewWriter(&b)
	q.Write([]byte(strings.ReplaceAll(m.Text(), "\n", "\r\n")))
	q.Close()
	return b.Bytes()
}

// login is how some servers want the user and password that don't take PLAIN.
type login struct {
	user, password string
	step           int
}

func (l *login) Start(s *smtp.ServerInfo) (string, []byte, error) {
	if !s.TLS && !local(s.Name) {
		return "", nil, errors.New("the connection isn't encrypted")
	}
	return "LOGIN", nil, nil
}

func (l *login) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch l.step++; l.step {
	case 1:
		return []byte(l.user), nil
	case 2:
		return []byte(l.password), nil
	}
	return nil, errors.New("the mail server asks for more than a user and password")
}
