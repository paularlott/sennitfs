package app

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/alert"
	"github.com/paularlott/sennitfs/internal/chunkd"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/metrics"
	"github.com/paularlott/sennitfs/internal/wire"
)

// MetricsConfig is for who watches this process from outside.
type MetricsConfig struct {
	Listen string `toml:"listen" usage:"address to listen on for metrics (/metrics) and health checks (/livez, /readyz). Needs a token, unless only this machine can reach it"`
	// Token is asked for by /metrics.
	Token     string   `toml:"token,omitempty" env:"yes"`
	TokenFile string   `toml:"token_file,omitempty" usage:"file with the token needed to read /metrics" path:"yes"`
	Open      bool     `toml:"open,omitempty" usage:"allow anyone who can reach the address to read the metrics, without a token"`
	TLS       bool     `toml:"tls,omitempty" usage:"use HTTPS with a generated certificate. Clients must trust https-authority.pem from the data folder, which is the same on all machines with the cluster key"`
	TLSNames  []string `toml:"tls_names,omitempty" usage:"more host names and addresses to put in the generated certificate"`
	TLSCert   string   `toml:"tls_cert,omitempty" usage:"certificate file for metrics" path:"yes"`
	TLSKey    string   `toml:"tls_key,omitempty" usage:"key file of that certificate" path:"yes"`
}

// AlertsConfig says when masters tell people that something is wrong, and how. The
// active one does it, so all should have the same.
type AlertsConfig struct {
	EmailTo          []string `toml:"email_to,omitempty" usage:"email addresses to send alerts to"`
	EmailFrom        string   `toml:"email_from,omitempty" usage:"sender address of these emails"`
	SMTPServer       string   `toml:"smtp_server,omitempty" usage:"mail server to send them with, as host:port"`
	SMTPSecurity     string   `toml:"smtp_security,omitempty" usage:"encryption for the mail server: starttls, tls or off" default:"starttls, and tls for port 465"`
	SMTPUser         string   `toml:"smtp_user,omitempty" usage:"user name for the mail server" default:"none"`
	SMTPPassword     string   `toml:"smtp_password,omitempty" env:"yes"`
	SMTPPasswordFile string   `toml:"smtp_password_file,omitempty" usage:"file with the password for the mail server" path:"yes"`
	// WebhookURL often has a secret in it, so it is treated as one.
	WebhookURL        string `toml:"webhook_url,omitempty" env:"yes"`
	WebhookURLFile    string `toml:"webhook_url_file,omitempty" usage:"file with the webhook URL. Alerts are posted to it as JSON" path:"yes"`
	WebhookSecret     string `toml:"webhook_secret,omitempty" env:"yes"`
	WebhookSecretFile string `toml:"webhook_secret_file,omitempty" usage:"file with a secret to sign the webhook messages" path:"yes"`
	CAFile            string `toml:"ca_file,omitempty" usage:"CA certificates to trust for the mail server and webhook, in addition to the system's" path:"yes"`

	DownAfter   Duration `toml:"down_after,omitempty" usage:"alert when a master, chunk server or disk is down for this long" default:"2m"`
	CopiesAfter Duration `toml:"copies_after,omitempty" usage:"alert when chunks have too few copies for this long" default:"30m"`
	RemindEvery Duration `toml:"remind_every,omitempty" usage:"how often to send a reminder while a problem continues, 24h or more" default:"24h"`
	DiskFull    int      `toml:"disk_full,omitempty" usage:"alert when a disk is this percentage full" default:"90"`
	ClusterFull int      `toml:"cluster_full,omitempty" usage:"alert when all disks together are this percentage full" default:"85"`
	QuotaFull   int      `toml:"quota_full,omitempty" usage:"alert when a bucket has used this percentage of its quota" default:"90"`
}

func isLocal(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(h)
	return err == nil && (h == "localhost" || ip != nil && ip.IsLoopback())
}

// checkMonitor checks both sections, but for what is in other files: who only asks
// the cluster something may not be able to read those.
func (c *Config) checkMonitor() error {
	if m := c.Metrics; m != nil {
		if _, _, err := net.SplitHostPort(m.Listen); err != nil {
			return errors.New("[metrics] needs listen, as host:port")
		}
		if token := m.Token != "" || m.TokenFile != ""; !token && !m.Open && !isLocal(m.Listen) {
			return errors.New("[metrics] would show others the names of servers, disks and buckets: set token_file, or open = true if they may see that")
		}
	}
	a := c.Alerts
	if a == nil {
		return nil
	}
	for _, x := range []struct {
		name string
		v    int
	}{{"disk_full", a.DiskFull}, {"cluster_full", a.ClusterFull}, {"quota_full", a.QuotaFull}} {
		if x.v < 0 || x.v > 100 {
			return fmt.Errorf("%s is in percent, from 1 to 100", x.name)
		}
	}
	if a.DownAfter < 0 || a.CopiesAfter < 0 {
		return errors.New("down_after and copies_after can't be negative")
	}
	if a.RemindEvery != 0 && a.RemindEvery < Duration(24*time.Hour) {
		return errors.New("remind_every has to be at least 24h")
	}
	if e := a.email(); e != nil {
		if a.SMTPPasswordFile != "" {
			e.Password = "read later"
		}
		if err := e.Check(); err != nil {
			return fmt.Errorf("[alerts]: %w", err)
		}
	}
	return nil
}

// email is nil if there is none to be sent.
func (a *AlertsConfig) email() *alert.Email {
	if len(a.EmailTo) == 0 && a.SMTPServer == "" && a.EmailFrom == "" {
		return nil
	}
	e := &alert.Email{Server: a.SMTPServer, Security: a.SMTPSecurity, User: a.SMTPUser, Password: a.SMTPPassword, From: a.EmailFrom, To: a.EmailTo}
	if e.Security == "" {
		e.Security = alert.StartTLS
		if _, p, _ := net.SplitHostPort(e.Server); p == "465" {
			e.Security = alert.TLS
		}
	}
	return e
}

// alerts is what a master is to know for them.
func (c *Config) alerts() (out alert.Config, err error) {
	a := c.Alerts
	if a == nil {
		return out, nil
	}
	out.Limits = alert.Limits{DiskFull: a.DiskFull, SpaceFull: a.ClusterFull, QuotaFull: a.QuotaFull}
	out.Times = alert.Times{Down: time.Duration(a.DownAfter), Copies: time.Duration(a.CopiesAfter), Remind: time.Duration(a.RemindEvery)}
	var roots *x509.CertPool
	if a.CAFile != "" {
		b, err := os.ReadFile(c.file(a.CAFile))
		if err != nil {
			return out, fmt.Errorf("ca_file: %w", err)
		}
		if roots, err = x509.SystemCertPool(); err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(b) {
			return out, errors.New("ca_file has no certificates")
		}
	}
	if e := a.email(); e != nil {
		if e.Password, err = c.secret(a.SMTPPassword, a.SMTPPasswordFile); err != nil {
			return out, fmt.Errorf("smtp_password_file: %w", err)
		}
		if err := e.Check(); err != nil {
			return out, fmt.Errorf("[alerts]: %w", err)
		}
		e.Roots = roots
		out.Ways = append(out.Ways, e)
	}
	to, err := c.secret(a.WebhookURL, a.WebhookURLFile)
	if err != nil {
		return out, fmt.Errorf("webhook_url_file: %w", err)
	}
	key, err := c.secret(a.WebhookSecret, a.WebhookSecretFile)
	if err != nil {
		return out, fmt.Errorf("webhook_secret_file: %w", err)
	}
	if to == "" {
		if a.WebhookURLFile != "" || key != "" {
			return out, errors.New("[alerts]: there is no address for the webhook")
		}
		return out, nil
	}
	if a.WebhookSecretFile != "" && key == "" {
		return out, errors.New("webhook_secret_file is empty")
	}
	w, err := alert.NewWebhook(to, key, roots)
	if err != nil {
		return out, fmt.Errorf("[alerts]: %w", err)
	}
	out.Ways = append(out.Ways, w)
	return out, nil
}

// monitor shows how this process is, if that is configured. The roles are entered
// as they start.
type monitor struct {
	token *[32]byte // its hash, nil for none

	mu       sync.Mutex
	roles    []string // once all run
	master   *master.Master
	chunks   *chunkd.Server
	gateways *reach
	clients  map[string]*client.Client // by kind
	servers  []*metrics.HTTP
}

// monitor begins to listen before the roles start, as that can take a while.
func (c *Config) monitor(log *slog.Logger, closers *[]func()) (*monitor, error) {
	m := &monitor{}
	o := c.Metrics
	if o == nil {
		return m, nil
	}
	token, err := c.secret(o.Token, o.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	if token != "" {
		h := sha256.Sum256([]byte(token))
		m.token = &h
	} else if o.TokenFile != "" {
		return nil, errors.New("metrics: token_file is empty")
	}
	conf, err := c.tls(o.https(), o.Listen)
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	l, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	log.Info("metrics are ready", "addr", l.Addr().String())
	if conf != nil {
		l = tls.NewListener(l, conf)
	}
	s := &http.Server{Handler: metrics.Handler(m.token, m.metrics, m.dead, m.unready), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug)}
	go s.Serve(l)
	*closers = append(*closers, func() { s.Close() })
	return m, nil
}

// count has the requests to a server counted.
func (m *monitor) count(name string, h http.Handler) http.Handler {
	s := &metrics.HTTP{Name: name}
	m.mu.Lock()
	m.servers = append(m.servers, s)
	m.mu.Unlock()
	return s.Wrap(h)
}

// running is called when all roles run.
func (m *monitor) running(roles []string, ms *master.Master, cs *chunkd.Server, remote func() *wire.Remote) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.roles, m.master, m.chunks = roles, ms, cs
	for _, r := range roles {
		if r != "master" && r != "chunks" {
			m.gateways = &reach{remote: remote()}
		}
	}
}

// stopping is called before the roles are stopped: nothing is asked of them after.
func (m *monitor) stopping() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.roles, m.master, m.chunks, m.gateways, m.clients = nil, nil, nil, nil, nil
}

const stopped = "master: it no longer takes part. The log says why"

// dead says what only starting again can help with.
func (m *monitor) dead() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.master != nil {
		if dead, _ := m.master.Well(); dead != nil {
			return []string{stopped}
		}
	}
	return nil
}

// unready says why this process can't do its work now.
func (m *monitor) unready(ctx context.Context) (l []string) {
	m.mu.Lock()
	if m.roles == nil {
		m.mu.Unlock()
		return []string{"it is starting or stopping"}
	}
	if m.master != nil {
		if dead, err := m.master.Well(); dead != nil {
			l = append(l, stopped)
		} else if err != nil {
			l = append(l, "master: "+err.Error())
		}
	}
	if m.chunks != nil {
		if err := m.chunks.Well(); err != nil {
			l = append(l, "chunks: "+err.Error())
		}
	}
	g, roles := m.gateways, m.roles
	m.mu.Unlock()
	if g != nil && !g.works(ctx) {
		for _, r := range roles {
			if r != "master" && r != "chunks" {
				l = append(l, r+": no active master answers")
			}
		}
	}
	return l
}

// client is for the client that a role works with.
func (m *monitor) client(kind string, c *client.Client) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clients == nil {
		m.clients = map[string]*client.Client{}
	}
	m.clients[kind] = c
}

// metrics is called with nothing held, and keeps the roles from being stopped
// meanwhile.
func (m *monitor) metrics() []byte {
	w := &metrics.Writer{}
	m.mu.Lock()
	defer m.mu.Unlock()
	metrics.Process(w, m.roles)
	metrics.Servers(w, m.servers)
	held := map[string]int64{}
	for kind, c := range m.clients {
		held[kind] = client.UploadBytes - c.UploadRoom()
	}
	metrics.Uploads(w, held)
	if m.chunks != nil {
		metrics.Traffic(w, m.chunks.Counts())
	}
	if m.master != nil {
		n, seen := m.master.Node().Status(), m.master.Look()
		s := &metrics.MasterState{Active: m.master.IsActive(), Epoch: n.Promised, Last: n.Last.Index, Applied: n.Applied}
		s.Queries, s.Changes = m.master.Counts()
		metrics.Master(w, s)
		if seen != nil {
			metrics.Cluster(w, seen.Status, seen.Buckets)
		}
	}
	return w.Bytes()
}

// reach finds out whether an active master answers, not more often than every few
// seconds, whoever asks.
type reach struct {
	remote *wire.Remote
	mu     sync.Mutex
	at     time.Time
	ok     bool
}

func (r *reach) works(ctx context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.at) < 5*time.Second {
		return r.ok
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	r.ok = false
	for try := 0; !r.ok && try < 6 && ctx.Err() == nil; try++ {
		one, stop := context.WithTimeout(ctx, time.Second)
		_, err := r.remote.Query(one, &meta.Query{Name: "info", Body: meta.Encode(&meta.QInfo{})})
		stop()
		r.ok = err == nil
	}
	r.at = time.Now()
	return r.ok
}
