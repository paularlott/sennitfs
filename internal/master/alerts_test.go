package master_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/alert"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// hook takes in messages.
type hook struct {
	*httptest.Server
	mu  sync.Mutex
	got []hooked
	bad bool // it refuses
}

type hooked struct {
	Master           string
	Test             bool
	New, Over, Still []struct{ Key string }
}

func newHook(t *testing.T) *hook {
	h := &hook{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var x hooked
		if err := json.Unmarshal(b, &x); err != nil {
			t.Error(err)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.bad {
			w.WriteHeader(503)
			return
		}
		h.got = append(h.got, x)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *hook) refuse(yes bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.bad = yes
}

// said lists all messages that say of a key that it began (or is over).
func (h *hook) said(key string, over bool) (by []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.got {
		l := m.New
		if over {
			l = m.Over
		}
		for _, x := range l {
			if x.Key == key {
				by = append(by, m.Master)
			}
		}
	}
	return by
}

func active(l *lab) int {
	for i, r := range l.masters {
		if r != nil && r.m.Look() != nil {
			return i
		}
	}
	return -1
}

// One of three masters tells of a chunk server that is down, and the one that
// takes over doesn't again. It tells that the server is back.
func TestAlerts(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	way, err := alert.NewWebhook(h.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	l := newLab(t, 3, 0)
	l.change = func(c *master.Config) {
		c.Timing.Up = 2 * time.Second
		c.Alerts = alert.Config{Ways: []alert.Way{way}, Times: alert.Times{Every: 200 * time.Millisecond, Down: time.Second, Copies: time.Second, Full: time.Second, Late: time.Second,
			Differ: time.Second, Odd: time.Second, Over: time.Second, Gather: 300 * time.Millisecond, Retry: 200 * time.Millisecond}}
	}
	for i := range l.masters { // with that
		l.stop(i)
	}
	for i := range l.masters {
		l.start(i)
	}
	l.chunk("c1", l.root())
	_, stop := l.chunk("c2", l.root())
	c := l.client("gateway")
	if _, err := c.CreateBucket(t.Context(), &meta.CreateBucket{Name: "files", Copies: 2}); err != nil {
		t.Fatal(err)
	}
	put(t, c, "a", "content")
	keys := func() (k []string) {
		if s, err := c.Status(t.Context()); err == nil && s.AlertsAt != 0 {
			for _, a := range s.Alerts {
				if a.Raised != 0 && !a.Ending {
					k = append(k, a.Key)
				}
			}
			slices.Sort(k)
			return append(k, "-")
		}
		return nil
	}
	l.wait("a first look", func() bool { return active(l) >= 0 })
	l.wait("all to be well", func() bool { return slices.Equal(keys(), []string{"-"}) })
	s, err := c.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range s.Servers {
		if x.Version == "" || time.Duration(x.ClockBy).Abs() > time.Second {
			t.Errorf("%s: version %q, clock by %v", x.ID, x.Version, time.Duration(x.ClockBy))
		}
	}
	for _, x := range s.Masters {
		if x.Version == "" || time.Duration(x.ClockBy).Abs() > time.Second {
			t.Errorf("%s: version %q, clock by %v", x.ID, x.Version, time.Duration(x.ClockBy))
		}
	}

	// While it can't be told, it is tried again.
	h.refuse(true)
	stop()
	l.wait("the alert", func() bool { return slices.Contains(keys(), "server/c2") })
	l.wait("the trouble with telling", func() bool { return slices.Contains(keys(), "sending/webhook") })
	h.refuse(false)
	l.wait("the message", func() bool { return len(h.said("server/c2", false)) > 0 })
	l.wait("the message about copies", func() bool { return len(h.said("copies/", false)) > 0 })

	was := active(l)
	name := l.peers[was].ID
	if by := h.said("server/c2", false); !slices.Equal(by, []string{name}) {
		t.Errorf("told by %v, and %s is active", by, name)
	}
	l.stop(was)
	l.wait("another master", func() bool { i := active(l); return i >= 0 && i != was })
	next := l.peers[active(l)].ID
	l.wait("word of the master", func() bool { return slices.Contains(h.said("master/"+name, false), next) })
	if by := h.said("server/c2", false); len(by) != 1 {
		t.Errorf("told again after another took over: %v", by)
	}

	// With all masters started again it is still known.
	for i := range l.masters {
		l.stop(i)
	}
	for i := range l.masters {
		l.start(i)
	}
	l.wait("all masters", func() bool { return len(h.said("master/"+name, true)) == 1 })
	if by := h.said("server/c2", false); len(by) != 1 {
		t.Errorf("told again after a restart of all: %v", by)
	}

	l.chunk("c2", l.root())
	l.wait("word that it is back", func() bool { return len(h.said("server/c2", true)) > 0 })
	l.wait("all to be well again", func() bool { return slices.Equal(keys(), []string{"-"}) })
	if by := h.said("server/c2", true); len(by) != 1 {
		t.Errorf("told %d times that it is back", len(by))
	}

	// Who asks for a test has to be an admin.
	var r wire.AlertTested
	admin := l.callerAs(l.newKey("admin", wire.RoleAdmin, false))
	s3 := l.callerAs(l.newKey("s3", wire.RoleS3, false))
	ask := func(c *wire.Caller) error {
		r = wire.AlertTested{}
		return c.Call(t.Context(), l.peers[0].Addr, "/master/alert-test", struct{}{}, &r)
	}
	if err := ask(s3); meta.CodeOf(err) != meta.Denied {
		t.Error("an S3 server may:", err)
	}
	if err := ask(admin); err != nil || r.Master != "m1" || len(r.Ways) != 1 || r.Ways[0].Error != "" {
		t.Error(err, r)
	}
	h.refuse(true)
	if err := ask(admin); err != nil || len(r.Ways) != 1 || !strings.Contains(r.Ways[0].Error, "503") {
		t.Error(r)
	}
}
