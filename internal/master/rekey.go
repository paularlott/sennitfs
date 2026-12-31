package master

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// Changing the cluster key while the cluster runs: see "Another cluster key" in
// docs/design.md. Masters have both keys for a while, and believe both. This is
// about what is made with one of them.

// rekeyLevel is from which on all masters know the commands for this.
const rekeyLevel = 7

// agreed is the newest cluster key that all masters have. What others are to
// check or read later is made with that one.
func (m *Master) agreed() wire.ClusterKey {
	r := m.cfg.Keys
	if len(r) > 1 && len(m.without()) > 0 {
		return r.Old()
	}
	return r[0]
}

// without names the masters that don't have the newest cluster key, as far as is
// known.
func (m *Master) without() (l []string) {
	id := m.cfg.Keys[0].ID()
	masters := m.masters().Masters
	m.peers.mu.Lock()
	defer m.peers.mu.Unlock()
	for _, p := range masters {
		if p.ID == m.cfg.ID {
			continue
		}
		if x, ok := m.peers.last[p.ID]; !ok || time.Since(x.at) > 5*time.Second {
			l = append(l, "master "+p.ID+" (not heard from)")
		} else if !slices.Contains(x.st.Keys, id) {
			l = append(l, "master "+p.ID)
		}
	}
	return l
}

// secrets encrypts those of S3 users.
type secrets []cipher.AEAD // by cluster key, as in the ring

func newSecrets(r wire.Ring) (s secrets, err error) {
	for _, k := range r {
		block, err := aes.NewCipher(k.Derive("s3 secrets"))
		if err != nil {
			return nil, err
		}
		g, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		s = append(s, g)
	}
	return s, nil
}

func (s secrets) seal(n int, user, secret string) []byte {
	nonce := make([]byte, s[n].NonceSize())
	rand.Read(nonce)
	return s[n].Seal(nonce, nonce, []byte(secret), []byte(user))
}

// open returns a user's secret, and which key it is encrypted with.
func (s secrets) open(u *meta.User) (secret []byte, by int, err error) {
	for n, g := range s {
		if len(u.Secret) < g.NonceSize() {
			return nil, 0, &meta.Error{Code: meta.Internal, Text: "the user's secret is damaged"}
		}
		if secret, err = g.Open(nil, u.Secret[:g.NonceSize()], u.Secret[g.NonceSize():], []byte(u.Key)); err == nil {
			return secret, n, nil
		}
	}
	return nil, 0, &meta.Error{Code: meta.Internal, Text: "the user's secret can't be decrypted with this cluster key"}
}

// sealBy says which key a new secret is encrypted with. One with the newest is
// proof that all masters had it once.
func (m *Master) sealBy() int {
	if len(m.cfg.Keys) == 1 || m.agreed() == m.cfg.Keys[0] {
		return 0
	}
	_, by, err := m.secretsBy()
	if err == nil && by[0] > 0 {
		return 0
	}
	return len(m.cfg.Keys) - 1
}

// secretsBy lists the users, and counts them by the key their secret is encrypted
// with.
func (m *Master) secretsBy() (l []*meta.User, by []int, err error) {
	if err := m.state.View(func(v *meta.View) error { l = v.Users(); return nil }); err != nil {
		return nil, nil, err
	}
	by = make([]int, len(m.cfg.Keys))
	for _, u := range l {
		if _, n, err := m.secrets.open(u); err == nil {
			by[n]++
		}
	}
	return l, by, nil
}

// rekeying encrypts the secrets of all users with the new cluster key, once every
// master has it.
func (t *term) rekeying() {
	m := t.m
	if len(m.cfg.Keys) < 2 {
		return
	}
	for sleep(t.ctx, 2*time.Second) {
		if t.level() < rekeyLevel || m.agreed() != m.cfg.Keys[0] {
			continue
		}
		l, _, err := m.secretsBy()
		if err != nil {
			continue
		}
		done := 0
		for _, u := range l {
			secret, by, err := m.secrets.open(u)
			if err != nil || by == 0 {
				continue
			}
			err = m.own(t.ctx, "user-rekey", &meta.UserRekey{Key: u.Key, Was: u.Secret, Is: m.secrets.seal(0, u.Key, string(secret))}, nil)
			if err != nil {
				t.log.Warn("encrypting a user's secret with the new cluster key", "user", u.Name, "error", err)
				break
			}
			done++
		}
		if done > 0 {
			t.log.Info("secrets of users are encrypted with the new cluster key now", "users", done)
		}
	}
}

func (t *term) level() (n int) {
	t.view(func(v *meta.View) error { n = v.Info().Level; return nil })
	return n
}

// unsaved are parts that have what they need for the new cluster key, but not in
// their key file.
type unsaved struct {
	mu sync.Mutex
	m  map[string]string // by the key's id
}

func (x *unsaved) set(id, why string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.m == nil {
		x.m = map[string]string{}
	}
	if x.m[id] = why; why == "" {
		delete(x.m, id)
	}
}

func (x *unsaved) get(id string) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.m[id]
}

// renew gives a part the certificates of the cluster keys there are, and notes
// when it has them.
func (m *Master) renew(ctx context.Context, q *wire.Renew) (*wire.Renewed, error) {
	who := wire.Who(ctx)
	if who == nil || who.Cluster {
		return &wire.Renewed{}, nil
	}
	t, err := m.willing(ctx)
	if err != nil {
		return nil, err
	}
	k := m.state.Keys().Get(who.ID)
	if k == nil {
		return nil, &meta.Error{Code: meta.Denied, Text: "the key " + who.Name + " was revoked"}
	}
	a, err := m.cfg.Keys.Renew(q, k)
	if err != nil {
		return nil, err
	}
	t.unsaved.set(k.ID, q.Failed)
	newest := m.cfg.Keys[0].ID()
	if a.Made == nil && q.Failed == "" && k.By != newest && (k.By != "" || len(m.cfg.Keys) > 1) && t.level() >= rekeyLevel {
		if err := m.own(ctx, "key-renewed", &meta.KeyRenewed{ID: k.ID, By: newest}, nil); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// keyChange says how far a change of the cluster key is, nil if there is none.
func (t *term) keyChange(s *meta.Status) (*meta.KeyChange, error) {
	m := t.m
	if len(m.cfg.Keys) < 2 {
		return nil, nil
	}
	id := m.cfg.Keys[0].ID()
	c := &meta.KeyChange{New: id, Old: m.cfg.Keys.Old().ID(), Without: m.without()}
	// Others with the cluster key are in gossip, which takes that key.
	masters := map[string]bool{}
	for _, x := range s.Masters {
		masters[x.ID] = true
	}
	keys := m.state.Keys()
	own := map[string]bool{} // names of those that have a key of their own
	var l []*meta.Key
	for _, k := range keys.IDs {
		if x := keys.Get(k); x != nil {
			l = append(l, x)
			own[x.Name] = true
		}
	}
	heard := map[string]bool{}
	for _, x := range s.Members {
		if x.State == "Alive" {
			heard[x.ID] = true
			if x.InGossip && !masters[x.ID] && !slices.Contains(x.Keys, id) {
				c.Without = append(c.Without, x.Role+" "+x.ID)
			}
		}
	}
	for _, x := range s.Servers {
		if !heard[x.ID] && !own[x.ID] {
			c.Without = append(c.Without, "chunk server "+x.ID+" (not heard from)")
		}
	}
	sort.Slice(l, func(i, j int) bool { return l[i].Name < l[j].Name })
	for _, k := range l {
		if k.By == id {
			continue
		}
		name := "the key " + k.Name
		if k.User != "" {
			name = "the token of user " + k.User
			for _, u := range m.users() {
				if u.Key == k.User {
					name = "the token of " + u.Name
				}
			}
		}
		if why := t.unsaved.get(k.ID); why != "" {
			name += " (its file can't be written: " + why + ")"
		}
		c.Parts = append(c.Parts, name)
	}
	_, by, err := m.secretsBy()
	if err != nil {
		return nil, err
	}
	c.Secrets = by[len(by)-1]
	c.Level = t.level() >= rekeyLevel
	return c, nil
}

func (m *Master) users() (l []*meta.User) {
	m.state.View(func(v *meta.View) error { l = v.Users(); return nil })
	return l
}
