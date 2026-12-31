package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/alert"
	"github.com/paularlott/sennitfs/internal/wire"
)

type logged struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logged) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// ports are free ones on this machine, the first with the next free too, for
// gossip.
func ports(t *testing.T, n int) (l []string) {
	t.Helper()
	for try := 0; len(l) < n; try++ {
		a, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil || try > 100 {
			t.Fatal("no ports", err)
		}
		defer a.Close()
		b, err := net.Listen("tcp", next(a.Addr().String()))
		if err != nil {
			continue
		}
		defer b.Close()
		l = append(l, a.Addr().String())
	}
	return l
}

func ask(t *testing.T, addr, path, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+addr+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

// A whole process with all that can be watched, and one that lost its master.
func TestMonitor(t *testing.T) {
	t.Parallel()
	dir, p := t.TempDir(), ports(t, 6)
	key := wire.NewClusterKey().String()
	start := func(name, conf string) (log *logged, stop func()) {
		f := filepath.Join(dir, name+".toml")
		if err := os.WriteFile(f, []byte(fmt.Sprintf("name = %q\nmasters = [\"m1=%s\"]\ndata = %q\ncluster_key = %q\n", name, p[0], name, key)+conf), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(f)
		if err != nil {
			t.Fatal(err)
		}
		log = &logged{}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, c, Flags{}, slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})))
		}()
		stop = sync.OnceFunc(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
		t.Cleanup(stop)
		return log, stop
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("metrics-T0KEN\n"), 0600); err != nil {
		t.Fatal(err)
	}
	all, stopAll := start("m1", fmt.Sprintf("listen = %q\n[master]\n[chunks]\ndisks = [\"disk\"]\n[ui]\nlisten = %q\npassword = \"ui-PASSW0RD\"\n[metrics]\nlisten = %q\ntoken_file = \"token\"\n"+
		"[alerts]\nwebhook_url = \"http://127.0.0.1:1/hook-S3CRET\"\nwebhook_secret = \"sign-S3CRET\"\n", p[0], p[1], p[2]))
	start("gate", fmt.Sprintf("listen = %q\n[s3]\nlisten = %q\n[metrics]\nlisten = %q\n", p[3], p[4], p[5]))

	wait := func(what string, ok func() bool) {
		t.Helper()
		for range 300 {
			if ok() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("waited too long for %s\n%s", what, all)
	}
	is := func(addr, path string, code int) func() bool {
		return func() bool { c, _ := ask(t, addr, path, ""); return c == code }
	}
	wait("the first to be ready", is(p[2], "/readyz", 200))
	wait("the second to be ready", is(p[5], "/readyz", 200))
	for _, a := range []string{p[2], p[5]} {
		if c, b := ask(t, a, "/livez", ""); c != 200 || b != "alive\n" {
			t.Error(c, b)
		}
		if c, _ := ask(t, a, "/", ""); c != 404 {
			t.Error("something else is served:", c)
		}
	}
	for token, want := range map[string]int{"": 401, "wrong": 401, "metrics-T0KEN": 200} {
		if c, b := ask(t, p[2], "/metrics", token); c != want || want == 401 && strings.Contains(b, "sennit_") {
			t.Errorf("with the token %q: %d %s", token, c, b)
		}
	}
	if c, _ := ask(t, p[4], "/", ""); c != 403 {
		t.Error("S3 without a signature:", c)
	}
	var text string
	wait("the cluster's metrics", func() bool {
		_, text = ask(t, p[2], "/metrics", "metrics-T0KEN")
		return strings.Contains(text, "sennit_cluster_chunks_in_state")
	})
	for _, want := range []string{"sennit_master_active 1\n", `sennit_cluster_server_up{server="m1"} 1`, `sennit_role{role="chunks"} 1`, `sennit_chunks_bytes_total{what="read"}`, "sennit_build_info{", `sennit_cluster_disk_up{server="m1"`} {
		if !strings.Contains(text, want) {
			t.Errorf("no %s in\n%s", want, text)
		}
	}
	_, gate := ask(t, p[5], "/metrics", "")
	if !strings.Contains(gate, `sennit_http_requests_total{server="s3",method="GET",code="4xx"} 1`) || strings.Contains(gate, "sennit_cluster_") || strings.Contains(gate, "sennit_master_") {
		t.Error(gate)
	}
	for _, secret := range []string{"T0KEN", "S3CRET", "PASSW0RD", key} {
		if strings.Contains(text+gate+all.String(), secret) {
			t.Errorf("%s is shown or logged", secret)
		}
	}

	stopAll()
	wait("the second to notice", is(p[5], "/readyz", 503))
	if c, b := ask(t, p[5], "/readyz", ""); c != 503 || b != "s3: no active master answers\n" {
		t.Error(c, b)
	}
	if c, _ := ask(t, p[5], "/livez", ""); c != 200 {
		t.Error("starting it again wouldn't help, and it says so:", c)
	}
}

func TestMonitorSettings(t *testing.T) {
	const mail = "email_to = [\"a@example.com\"]\nemail_from = \"b@example.com\"\nsmtp_server = \"mail.example.com:587\"\n"
	for conf, want := range map[string]string{
		"[metrics]\nlisten = \"127.0.0.1:1\"\n":                  "",
		"[metrics]\nlisten = \"[::1]:1\"\n":                      "",
		"[metrics]\nlisten = \"localhost:1\"\n":                  "",
		"[metrics]\n":                                            "needs listen",
		"[metrics]\nlisten = \":1\"\n":                           "set token_file",
		"[metrics]\nlisten = \"10.0.0.1:1\"\n":                   "set token_file",
		"[metrics]\nlisten = \"10.0.0.1:1\"\nopen = true\n":      "",
		"[metrics]\nlisten = \"10.0.0.1:1\"\ntoken = \"x\"\n":    "",
		"[metrics]\nlisten = \"127.0.0.1:1\"\ntls_key = \"x\"\n": "go together",
		"[alerts]\n":                                 "",
		"[alerts]\n" + mail:                          "",
		"[alerts]\ndisk_full = 101\n":                "percent",
		"[alerts]\nremind_every = \"1h\"\n":          "at least 24h",
		"[alerts]\nemail_to = [\"a@example.com\"]\n": "smtp_server",
		"[alerts]\n" + mail + "smtp_user = \"u\"\n":  "go together",
		"[alerts]\n" + mail + "smtp_user = \"u\"\nsmtp_password_file = \"none\"\n": "", // read when a master starts
		"[alerts]\n" + mail + "smtp_security = \"none\"\n":                         "starttls, tls or off",
	} {
		_, err := load(t, write(t, conf))
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", conf, err)
		}
	}
}

func TestEmailSettings(t *testing.T) {
	pw := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pw, []byte("the password\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for port, want := range map[string]string{"587": alert.StartTLS, "465": alert.TLS} {
		c, err := load(t, write(t, "[alerts]\nemail_to = [\"a@example.com\"]\nemail_from = \"b@example.com\"\nsmtp_user = \"u\"\nsmtp_password_file = \""+pw+"\"\nsmtp_server = \"mail.example.com:"+port+"\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		a, err := c.alerts()
		if err != nil || len(a.Ways) != 1 {
			t.Fatal(a, err)
		}
		if e := a.Ways[0].(*alert.Email); e.Security != want || e.Password != "the password" || e.User != "u" {
			t.Errorf("port %s: %s as %s", port, e.Security, e.User)
		}
	}
}

func TestAlertsSecrets(t *testing.T) {
	dir := t.TempDir()
	file := func(name, s string) string {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte(s+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := write(t, "[alerts]\nwebhook_url = \"https://file.example.com/\"\nwebhook_secret_file = \""+file("secret", "from a file")+"\"\n")
	is := func(url, secret string, args ...string) {
		t.Helper()
		c, err := load(t, f, args...)
		if err != nil {
			t.Fatal(err)
		}
		u, err := c.secret(c.Alerts.WebhookURL, c.Alerts.WebhookURLFile)
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.secret(c.Alerts.WebhookSecret, c.Alerts.WebhookSecretFile)
		if u != url || s != secret || err != nil {
			t.Errorf("%q %q %v", u, s, err)
		}
		if a, err := c.alerts(); err != nil || len(a.Ways) != 1 {
			t.Error(a, err)
		}
	}
	is("https://file.example.com/", "from a file")
	is("https://flag.example.com/", "from a file", "--alerts-webhook-url-file", file("url", "https://flag.example.com/"))
	t.Setenv("SENNIT_ALERTS_WEBHOOK_URL", "https://env.example.com/")
	t.Setenv("SENNIT_ALERTS_WEBHOOK_SECRET", "from the environment")
	is("https://env.example.com/", "from the environment")
	is("https://flag.example.com/", "from the environment", "--alerts-webhook-url-file", file("url", "https://flag.example.com/"))
	if env := WithoutSettings(os.Environ()); strings.Contains(strings.Join(env, "\n"), "SENNIT_ALERTS") {
		t.Error("passed on")
	}
	// Without the section they are for another process.
	if c, err := load(t, write(t, "")); err != nil || c.Alerts != nil {
		t.Error(err)
	}
	c, err := load(t, write(t, "[alerts]\nca_file = \"/none/there\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.alerts(); err == nil {
		t.Error("no such file of authorities, and taken")
	}
}
