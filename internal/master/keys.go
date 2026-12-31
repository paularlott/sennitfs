package master

import (
	"context"
	"crypto/ed25519"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// asker is who a request came from, with what the records say of the key now.
func (m *Master) asker(ctx context.Context) (*meta.Asker, error) {
	who := wire.Who(ctx)
	if who == nil {
		return nil, &meta.Error{Code: meta.Denied, Text: "nobody may ask that"}
	}
	m.guests.saw(who.Version, wire.Host(ctx))
	if who.Cluster {
		return &meta.Asker{Cluster: true}, nil
	}
	k := m.state.Keys().Get(who.ID)
	if k == nil {
		if m.term.Load() == nil {
			return nil, m.notActive() // which may not have heard of it yet
		}
		return nil, &meta.Error{Code: meta.Denied, Text: "the key " + who.Name + " was revoked, or this cluster never had it"}
	}
	return &meta.Asker{Key: k, Proved: m.proved}, nil
}

// Admit says whether a key is good: see wire.Door.
func (m *Master) Admit(who *wire.Identity) error {
	_, err := m.asker(wire.As(m.ctx, who))
	return err
}

// proved checks a receipt. A copy that is given up is condemned first, and the
// record of that stays for at least DeleteWait. So of a younger receipt it is
// certain that a copy which is gone would be found out. An eighth is for clocks.
func (m *Master) proved(r *meta.Receipt) bool {
	if !m.receiptBy(r) {
		return false
	}
	now, wait := time.Now().UnixNano(), int64(m.cfg.Timing.DeleteWait)
	age := now - r.At
	return age < wait-wait/8 && age > -wait/8
}

// receiptBy says whether the chunk server that a receipt names signed it, with any
// of the cluster keys there are.
func (m *Master) receiptBy(r *meta.Receipt) bool {
	return slices.ContainsFunc(m.receiptKeysOf(r.Copy.Server), r.Proved)
}

// receiptKeysOf are a chunk server's keys for its receipts. Making them takes
// longer than all else about a receipt, so they are kept.
func (m *Master) receiptKeysOf(server string) [][]byte {
	m.receiptMu.RLock()
	k := m.receiptKeys[server]
	m.receiptMu.RUnlock()
	if k != nil {
		return k
	}
	for _, c := range m.cfg.Keys {
		k = append(k, c.Derive(meta.ReceiptPurpose(server)))
	}
	m.receiptMu.Lock()
	defer m.receiptMu.Unlock()
	if m.receiptKeys == nil || len(m.receiptKeys) >= 1000 { // a made up receipt can name any
		m.receiptKeys = map[string][][]byte{}
	}
	m.receiptKeys[server] = k
	return k
}

// receiptOf checks what a chunk server answered about a copy: that it is from that
// server, and not from another part that has its address.
func (m *Master) receiptOf(r *meta.Receipt, server string, h meta.Hash) error {
	if r.Hash != h || r.Copy.Server != server || !m.receiptBy(r) {
		return errors.New("the answer isn't a receipt of chunk server " + server)
	}
	return nil
}

// pull has a chunk server fetch a chunk, and returns the copy that it made.
func (t *term) pull(s *server, r *wire.Pull, limit time.Duration) (cp meta.Copy, err error) {
	var rc meta.Receipt
	if err = t.call(s.Addr, "/chunks/pull", limit, r, &rc); err == nil {
		err = t.m.receiptOf(&rc, s.ID, r.Hash)
	}
	if err != nil {
		return meta.Copy{}, err
	}
	return rc.Copy, nil
}

// newKey signs a part's certificate. Only the public key was sent.
func (m *Master) newKey(c *meta.Command) (*meta.Command, error) {
	var n meta.NewKey
	if err := meta.Decode(c.Body, &n); err != nil {
		return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
	}
	return m.sign(c, meta.Key{Name: n.Name, Roles: n.Roles, Limited: n.Limited, Grants: n.Grants}, n.Public)
}

func (m *Master) sign(c *meta.Command, k meta.Key, public ed25519.PublicKey) (*meta.Command, error) {
	var roles []wire.Role
	for _, r := range k.Roles {
		roles = append(roles, wire.Role(r))
	}
	p := &meta.PutKey{Key: k}
	var err error
	if p.Made, err = m.cfg.Keys.Sign(public, k.Name, roles); err != nil {
		return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
	}
	if len(m.cfg.Keys) > 1 {
		p.Key.By = m.cfg.Keys[0].ID()
	}
	p.Key.ID = wire.KeyID(public)
	x := *c
	x.Op, x.Body = "key-put", meta.Encode(p)
	return &x, nil
}

// newToken does so with a user's token.
func (m *Master) newToken(c *meta.Command) (*meta.Command, error) {
	var n meta.NewToken
	err := meta.Decode(c.Body, &n)
	if err == nil && n.User == "" {
		err = errors.New("a token needs a user")
	}
	if err != nil {
		return nil, &meta.Error{Code: meta.Invalid, Text: err.Error()}
	}
	k, err := m.state.TokenKey(n.User)
	if err != nil {
		return nil, err
	}
	return m.sign(c, k, n.Public)
}

// owners has the keys that sessions were opened with, of those that asked since
// this master took over.
type owners struct {
	mu sync.RWMutex
	m  map[uint64]string
}

func (o *owners) Get(id uint64) (string, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	k, ok := o.m[id]
	return k, ok
}

func (o *owners) Set(id uint64, k string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.m == nil || len(o.m) >= 10_000 { // nearly all have ended
		o.m = map[uint64]string{}
	}
	o.m[id] = k
}

// watch answers a watcher.
func (m *Master) watch(ctx context.Context, w *meta.Watch) (*meta.Watched, error) {
	t := m.term.Load()
	if t == nil {
		return nil, m.notActive()
	}
	a, err := m.asker(ctx)
	if err != nil {
		return nil, err
	}
	w.By = a.ID()
	if w.Holds, err = m.state.MayHold(a, w.Holds); err != nil {
		return nil, err
	}
	// What a session keeps is nobody else's business.
	if k, ok := t.owners.Get(w.Session); w.Session != 0 && (!ok || k != w.By) {
		if err := m.state.View(func(v *meta.View) error {
			if s, there := v.Session(w.Session); there {
				k, ok = s.Key, true
				t.owners.Set(s.ID, s.Key)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if !ok || k != w.By {
			w.Session = 0
		}
	}
	r, err := t.hub.Poll(ctx, w, func(ctx context.Context) error {
		if err := m.node.ReadBarrier(ctx); err != nil {
			return m.fails(err)
		}
		return nil
	})
	if meta.CodeOf(err) == meta.NotActive {
		// Perhaps as it is just being handed over: then who to ask is known soon.
		if m.gate.enter(ctx) == nil {
			m.gate.left()
		}
		return nil, m.notActive()
	}
	if err != nil {
		return nil, err
	}
	// It waited, and what the key may do can have changed.
	if a, err = m.asker(ctx); err != nil {
		return nil, err
	}
	x := *r
	if x.Touched, err = m.state.TrimTouched(a, r.Touched); err == nil {
		x.ReadOnly, err = m.state.ReadOnly(a)
	}
	return &x, err
}

// keyed lists the parts that have keys of their own. They aren't in gossip, which
// takes the cluster key.
func (t *term) keyed() (out []meta.MemberStatus, err error) {
	add := func(x meta.MemberStatus) {
		if at := slices.IndexFunc(out, func(o meta.MemberStatus) bool { return o.ID == x.ID }); at < 0 {
			out = append(out, x)
		} else if !slices.Contains(strings.Split(out[at].Role, ","), x.Role) {
			out[at].Role += "," + x.Role
		}
	}
	state := func(silent, most time.Duration) string {
		if silent > most {
			return "Suspect"
		}
		return "Alive"
	}
	t.mu.Lock()
	for id, l := range t.live {
		if l.keyed {
			add(meta.MemberStatus{ID: id, Role: "chunks", Addr: l.hello.Server.Addr, State: state(time.Since(l.seen), t.m.cfg.Timing.Up)})
		}
	}
	t.mu.Unlock()
	var list []*meta.Session
	var now int64
	if err := t.view(func(v *meta.View) error { list, now = v.Sessions(), logNow(v); return nil }); err != nil {
		return nil, err
	}
	t.jobsMu.Lock()
	defer t.jobsMu.Unlock()
	for _, s := range list {
		if s.Key == "" || s.Kind == "cli" || s.Kind == "clone" {
			continue
		}
		name := strings.TrimSuffix(s.Gateway, "/"+s.Kind) // a mount has no such end
		add(meta.MemberStatus{ID: name, Role: s.Kind, Addr: t.hosts[s.ID], State: state(time.Duration(now-s.Renewed), 40*time.Second)})
	}
	return out, nil
}
