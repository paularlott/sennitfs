package alert

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// mailServer is a small SMTP server on this machine.
type mailServer struct {
	addr string
	tls  *tls.Config
	// How it behaves.
	implicit, noStartTLS, loginOnly, hang bool

	mu    sync.Mutex
	rcpts []string
	mails []string
	auth  string // user and password as they came
	plain bool   // a password or a mail came unencrypted
}

func (s *mailServer) start(t *testing.T) *mailServer {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s.addr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *mailServer) serve(c net.Conn) {
	defer func() { c.Close() }()
	c.SetDeadline(time.Now().Add(20 * time.Second))
	secure := s.implicit
	if s.implicit {
		c = tls.Server(c, s.tls)
	}
	if s.hang {
		io.Copy(io.Discard, c)
		return
	}
	r := bufio.NewReader(c)
	say := func(f string, a ...any) { fmt.Fprintf(c, f+"\r\n", a...) }
	line := func() string { l, _ := r.ReadString('\n'); return strings.TrimRight(l, "\r\n") }
	decoded := func(s string) string { b, _ := base64.StdEncoding.DecodeString(s); return string(b) }
	say("220 test")
	for {
		l := line()
		verb, rest, _ := strings.Cut(l, " ")
		s.mu.Lock()
		if !secure && (verb == "AUTH" || verb == "DATA") {
			s.plain = true
		}
		s.mu.Unlock()
		switch strings.ToUpper(verb) {
		case "EHLO":
			say("250-test")
			if !secure && !s.noStartTLS {
				say("250-STARTTLS")
			}
			if s.loginOnly {
				say("250 AUTH LOGIN")
			} else {
				say("250 AUTH PLAIN LOGIN")
			}
		case "STARTTLS":
			say("220 go on")
			x := tls.Server(c, s.tls)
			if x.Handshake() != nil {
				return
			}
			c, r, secure = x, bufio.NewReader(x), true
		case "AUTH":
			how, first, _ := strings.Cut(rest, " ")
			got := decoded(first)
			if how == "LOGIN" {
				say("334 " + base64.StdEncoding.EncodeToString([]byte("Username:")))
				user := decoded(line())
				say("334 " + base64.StdEncoding.EncodeToString([]byte("Password:")))
				got = "\x00" + user + "\x00" + decoded(line())
			}
			s.mu.Lock()
			s.auth = got
			s.mu.Unlock()
			if strings.HasSuffix(got, "wrong") {
				say("535 not %s", got[strings.LastIndex(got, "\x00")+1:]) // some do say it
				continue
			}
			say("235 good")
		case "RCPT":
			if strings.Contains(rest, "nobody") {
				say("550 no such user")
				continue
			}
			s.mu.Lock()
			s.rcpts = append(s.rcpts, rest)
			s.mu.Unlock()
			say("250 ok")
		case "DATA":
			say("354 go on")
			var b strings.Builder
			for x := line(); x != "."; x = line() {
				b.WriteString(strings.TrimPrefix(x, ".") + "\r\n")
			}
			s.mu.Lock()
			s.mails = append(s.mails, b.String())
			s.mu.Unlock()
			say("250 taken")
		case "QUIT":
			say("221 bye")
			return
		case "":
			return
		default:
			say("250 ok")
		}
	}
}

// certificate is one for 127.0.0.1, and who trusts it.
func certificate(t *testing.T) (*tls.Config, *x509.CertPool) {
	s := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(s.Close)
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	return &tls.Config{Certificates: s.TLS.Certificates}, pool
}

func aMessage() *Message {
	now := time.Now().UnixNano()
	return &Message{From: "m1", At: now, New: []Entry{
		{Key: "server/a", Kind: Server, Level: meta.AlertBad, Text: "Chunk server a is down.", Since: now, Raised: now},
		{Key: "disk/b /x", Kind: Disk, Level: meta.AlertBad, Text: "Disk /x on b: bröken\r\nBcc: someone@example.com", Since: now, Raised: now},
	}, Over: []Entry{{Key: "quota/q", Kind: Quota, Level: meta.AlertWarn, Text: "Bucket q has 91% of its quota.", Since: now, Raised: now, Gone: now, Over: now}}}
}

func TestEmail(t *testing.T) {
	conf, roots := certificate(t)
	for name, x := range map[string]struct {
		server   *mailServer
		security string
		untrusted,
		noUser bool
		password string
		to       []string
		fails    string
	}{
		"starttls":            {security: StartTLS},
		"tls":                 {server: &mailServer{implicit: true}, security: TLS},
		"login":               {server: &mailServer{loginOnly: true}, security: StartTLS},
		"off":                 {server: &mailServer{noStartTLS: true}, security: NoTLS, noUser: true},
		"no starttls there":   {server: &mailServer{noStartTLS: true}, security: StartTLS, fails: "doesn't offer STARTTLS"},
		"unknown authority":   {security: StartTLS, untrusted: true, fails: "certificate"},
		"the same with tls":   {server: &mailServer{implicit: true}, security: TLS, untrusted: true, fails: "certificate"},
		"wrong password":      {security: StartTLS, password: "quite wrong", fails: "535"},
		"unknown recipient":   {security: StartTLS, to: []string{"a@example.com", "nobody@example.com"}, fails: "550"},
		"a server that waits": {server: &mailServer{hang: true}, security: StartTLS, fails: "too long"},
	} {
		t.Run(name, func(t *testing.T) {
			s := x.server
			if s == nil {
				s = &mailServer{}
			}
			s.tls = conf
			s.start(t)
			e := &Email{Server: s.addr, Security: x.security, User: "sennit", Password: "a secret", From: "SennitFS <sennit@example.com>", To: []string{"a@example.com", "Bea <b@example.com>"}, Roots: roots}
			if x.untrusted {
				e.Roots = nil
			}
			if x.noUser {
				e.User, e.Password = "", ""
			}
			if x.password != "" {
				e.Password = x.password
			}
			if x.to != nil {
				e.To = x.to
			}
			if err := e.Check(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			if s.hang {
				ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
			}
			defer cancel()
			err := e.Send(ctx, aMessage())
			s.mu.Lock()
			defer s.mu.Unlock()
			if x.security != NoTLS && s.plain {
				t.Error("something came unencrypted")
			}
			if x.fails != "" {
				if err == nil || !strings.Contains(err.Error(), x.fails) || strings.Contains(err.Error(), e.Password) || len(s.mails) != 0 {
					t.Errorf("%v, %d sent", err, len(s.mails))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !x.noUser && s.auth != "\x00sennit\x00a secret" {
				t.Errorf("signed in with %q", s.auth)
			}
			if len(s.mails) != 1 || strings.Join(s.rcpts, " ") != "TO:<a@example.com> TO:<b@example.com>" {
				t.Fatal(s.mails, s.rcpts)
			}
			m, err := mail.ReadMessage(strings.NewReader(s.mails[0]))
			if err != nil {
				t.Fatal(err)
			}
			subject, _ := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
			body, _ := io.ReadAll(quotedprintable.NewReader(m.Body))
			if subject != "SennitFS: 2 problems" || m.Header.Get("Bcc") != "" || m.Header.Get("To") != `<a@example.com>, "Bea" <b@example.com>` {
				t.Error(subject, m.Header)
			}
			for _, want := range []string{"New:\r\n- Problem: Chunk server a is down. Since ", "Disk /x on b: bröken Bcc: someone@example.com. Since", "Over:\r\n- Bucket q has 91% of its quota. It was so from", "master m1"} {
				if !strings.Contains(string(body), want) {
					t.Errorf("no %q in\n%s", want, body)
				}
			}
		})
	}
}

func TestEmailSettings(t *testing.T) {
	good := Email{Server: "mail.example.com:587", Security: StartTLS, User: "u", Password: "p", From: "a@example.com", To: []string{"b@example.com"}}
	if err := good.Check(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Email){
		"no port":               func(e *Email) { e.Server = "mail.example.com" },
		"nobody":                func(e *Email) { e.To = nil },
		"no address":            func(e *Email) { e.To = []string{"b"} },
		"a line too many":       func(e *Email) { e.From = "a@example.com\r\nBcc: c@example.com" },
		"no sender":             func(e *Email) { e.From = "" },
		"a password for all":    func(e *Email) { e.Security = NoTLS },
		"no such security":      func(e *Email) { e.Security = "ssl" },
		"a user, no password":   func(e *Email) { e.Password = "" },
		"a password, but whose": func(e *Email) { e.User = "" },
	} {
		e := good
		if change(&e); e.Check() == nil {
			t.Error("taken:", name)
		}
	}
}

func TestWebhook(t *testing.T) {
	type got struct {
		at, sig string
		body    []byte
	}
	var last got
	status := 200
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			t.Error("it went elsewhere")
		}
		b, _ := io.ReadAll(r.Body)
		last = got{r.Header.Get(HeaderTime), r.Header.Get(HeaderSignature), b}
		if status == 307 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(status)
	}))
	defer s.Close()
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	const token = "/hooks/T0PSECRET"
	w, err := NewWebhook(s.URL+token, "key", roots)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Send(t.Context(), aMessage()); err != nil {
		t.Fatal(err)
	}
	if last.sig != "sha256="+Sign("key", last.at, last.body) || last.at == "" {
		t.Error("signature", last.sig)
	}
	var m struct {
		Text, Subject, Master string
		Test                  bool
		New, Over, Still      []struct {
			Key, Kind, Level, Text string
			Since                  time.Time
			Until                  *time.Time
		}
	}
	if err := json.Unmarshal(last.body, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.New) != 2 || m.New[0].Key != "server/a" || m.New[0].Until != nil || len(m.Over) != 1 || m.Over[0].Until == nil || m.Still == nil || m.Master != "m1" ||
		!strings.HasPrefix(m.Text, "SennitFS: 2 problems\n") {
		t.Errorf("%s", last.body)
	}
	for _, status = range []int{500, 404, 307} {
		if err := w.Send(t.Context(), aMessage()); err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) {
			t.Error(status, err)
		}
	}
	status = 200
	unsigned, _ := NewWebhook(s.URL, "", roots)
	if err := unsigned.Send(t.Context(), aMessage()); err != nil || last.sig != "" {
		t.Error(err, last.sig)
	}
	distrustful, _ := NewWebhook(s.URL+token, "", nil)
	last = got{}
	if err := distrustful.Send(t.Context(), aMessage()); err == nil || !strings.Contains(err.Error(), "certificate") || last.body != nil {
		t.Error("an unknown authority:", err)
	}
	s.Close()
	if err := w.Send(t.Context(), aMessage()); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Error("the address is shown:", err)
	}
	for _, bad := range []string{"", "ftp://x/S3CRET", "x/S3CRET", "http://", "https://a b/S3CRET"} {
		if _, err := NewWebhook(bad, "", nil); err == nil || strings.Contains(err.Error(), "S3CRET") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestSubject(t *testing.T) {
	bad, warn := Entry{Level: meta.AlertBad, Text: "A is down."}, Entry{Level: meta.AlertWarn, Text: "B is full."}
	for want, m := range map[string]Message{
		"A is down":                {New: []Entry{bad}, Still: []Entry{warn}},
		"1 problem and 1 warning":  {New: []Entry{bad, warn}},
		"all is well again":        {Over: []Entry{bad, warn}},
		"over: A is down":          {Over: []Entry{bad}, Still: []Entry{warn}},
		"still 2 warnings":         {Still: []Entry{warn, warn}},
		"a test, nothing is wrong": {Test: true},
	} {
		if got := m.Subject(); got != "SennitFS: "+want {
			t.Errorf("%q, not %q", got, want)
		}
	}
	var many []Entry
	for range 500 {
		many = append(many, bad)
	}
	if s := (&Message{New: many}).Text(); strings.Count(s, "A is down") != lines || !strings.Contains(s, "and 460 more") {
		t.Error(s)
	}
}
