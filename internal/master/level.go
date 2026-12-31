package master

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
)

// leveling raises the cluster's level once every master and chunk server has this
// version: see meta.Info.
func (t *term) leveling() {
	for sleep(t.ctx, 2*time.Second) {
		var now meta.Info
		if t.view(func(v *meta.View) error { now = v.Info(); return nil }) != nil || now.ChunkSize == 0 || now.Level >= version.Level() || len(t.behind()) > 0 {
			continue
		}
		if err := t.m.own(t.ctx, "level", &meta.SetLevel{Level: version.Level()}, nil); err != nil {
			t.log.Warn("raising the cluster's version", "error", err)
			continue
		}
		t.log.Info("all masters and chunk servers have this version now", "version", version.Version)
	}
}

// behind names those masters and chunk servers that don't have this version, as
// far as is known. One that is away may come back with the one before.
func (t *term) behind() (l []string) {
	need := version.Level()
	t.m.peers.mu.Lock()
	for _, p := range t.m.masters().Masters {
		if p.ID == t.m.cfg.ID {
			continue
		}
		if x, ok := t.m.peers.last[p.ID]; !ok || time.Since(x.at) > 5*time.Second {
			l = append(l, fmt.Sprintf("master %s (not heard from)", p.ID))
		} else if version.Of(x.st.Version) < need {
			l = append(l, fmt.Sprintf("master %s (%s)", p.ID, x.st.Version))
		}
	}
	t.m.peers.mu.Unlock()
	var servers []*meta.Server
	if t.view(func(v *meta.View) error { servers = v.Servers(); return nil }) != nil {
		return append(l, "?")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range servers {
		if x := t.live[s.ID]; x == nil {
			l = append(l, fmt.Sprintf("chunk server %s (not heard from)", s.ID))
		} else if version.Of(x.hello.Version) < need {
			l = append(l, fmt.Sprintf("chunk server %s (%s)", s.ID, x.hello.Version))
		}
	}
	return l
}

// guests are the clients that have another version than this master.
type guests struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func (g *guests) saw(ver, host string) {
	if version.Of(ver) == version.Level() || ver == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil || len(g.m) > 1000 {
		g.m = map[string]time.Time{}
	}
	g.m[host+" ("+ver+")"] = time.Now()
}

// list has those of the last minute.
func (g *guests) list() (l []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, at := range g.m {
		if time.Since(at) < time.Minute {
			l = append(l, k)
		}
	}
	slices.Sort(l)
	return l
}
