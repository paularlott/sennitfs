package wire

import (
	"crypto/ed25519"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/meta"
)

func holder(t *testing.T, r Ring) *PartKey {
	t.Helper()
	p, err := r.Part()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// asks has a part ask masters with these keys.
func asks(t *testing.T, r Ring, p *PartKey) *Renewed {
	t.Helper()
	k := &meta.Key{ID: p.ID, Name: p.Name}
	for _, x := range p.Roles {
		k.Roles = append(k.Roles, string(x))
	}
	a, err := r.Renew(p.Renewal(), k)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestParseRing(t *testing.T) {
	a, b, c := NewClusterKey(), NewClusterKey(), NewClusterKey()
	for _, r := range []Ring{{a}, {a, b}} {
		if x, err := ParseRing(r.String()); err != nil || !slices.Equal(x, r) {
			t.Error(x, err)
		}
	}
	for _, s := range []string{"", "x", a.String() + "\nx", a.String() + " " + a.String(), Ring{a, b, c}.String()} {
		if _, err := ParseRing(s); err == nil {
			t.Errorf("%q is taken", s)
		}
	}
}

// Everybody reaches everybody at each step of a change, and at the end nobody who
// has only the old key reaches anybody.
func TestChangeOfClusterKey(t *testing.T) {
	was, is := NewClusterKey(), NewClusterKey()
	before, both2, after := Ring{was}, Ring{is, was}, Ring{is}
	all := func(p *PartKey) *Door {
		yes := func(*Identity) error { return nil }
		return &Door{Masters: yes, Chunks: yes, Key: p}
	}
	reach := func(from, to *PartKey, path string, want bool, what string) {
		t.Helper()
		s, err := both(t, calling(t, from), "POST", open(t, to, all(to)), path)
		if (err == nil) != want {
			t.Errorf("%s: %q %v", what, s, err)
		}
	}
	chunks, mount := partKey(t, was, "c1", RoleChunks), partKey(t, was, "laptop", RoleMount)
	reached := func(what string, masters ...Ring) {
		t.Helper()
		for n, a := range masters {
			for _, b := range masters {
				reach(holder(t, a), holder(t, b), "/log/append", true, what+": master to master")
			}
			m := holder(t, a)
			what := fmt.Sprintf("%s, master %d", what, n)
			reach(m, chunks, "/chunks/list", true, what+": to a chunk server")
			reach(chunks, m, "/master/hello", true, what+": from a chunk server")
			reach(mount, m, "/master/query", true, what+": from a mount")
		}
	}
	reached("before", before, before)
	reached("the first master has the new key", both2, before)
	if !mount.Stale() {
		t.Error("the mount didn't see that there is another key")
	}
	a := asks(t, both2, mount)
	if new, err := mount.Take(a); !new || err != nil {
		t.Fatal(new, err)
	}
	reached("the mount has taken the new key", both2, before)
	reached("all masters have it", both2, both2)
	if new, err := chunks.Take(asks(t, both2, chunks)); !new || err != nil {
		t.Fatal(new, err)
	}
	if a := asks(t, both2, chunks); a.Made != nil {
		t.Error("it is told once more")
	}

	// Saved and read again it is the same.
	for _, p := range []*PartKey{mount, chunks} {
		f, err := p.File()
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range [][]byte{f, []byte(p.Token())} {
			x, err := ParsePartKey(b)
			if err != nil {
				t.Fatal(err)
			}
			if x.ID != p.ID || !slices.Equal(x.Known(), both2.IDs()) || !x.priv.Equal(p.priv) || x.Name != p.Name {
				t.Errorf("read back as %+v", x)
			}
		}
	}
	reached("the first master has dropped the old one", after, both2)

	thief := holder(t, before)
	thief2 := partKey(t, was, "admin", RoleAdmin)
	reach(thief, holder(t, both2), "/log/append", true, "the old key while it is good")
	reach(thief, holder(t, after), "/log/append", false, "the old key at a master that has dropped it")
	for _, p := range []*PartKey{mount, chunks} {
		if new, err := p.Take(asks(t, after, p)); !new || err != nil {
			t.Fatal(new, err)
		}
		if !slices.Equal(p.Known(), after.IDs()) {
			t.Error("the old key is still believed")
		}
	}
	reached("after", after, after)
	for _, x := range []*PartKey{thief, thief2} {
		reach(x, holder(t, after), "/master/query", false, "the old key at a master")
		reach(x, chunks, "/chunks/list", false, "the old key at a chunk server")
	}
	reach(mount, thief, "/master/query", false, "a mount to one that poses as a master with the old key")
	reach(mount, holder(t, both2), "/master/query", true, "a mount that is done, to a master that still has both")

	// Who was away all the time is shut out.
	reach(partKey(t, was, "old", RoleMount), holder(t, after), "/master/query", false, "a part that missed the change")
}

// Connections that are open are no way around it.
func TestChangeEndsConnections(t *testing.T) {
	was, is := NewClusterKey(), NewClusterKey()
	chunks, mount := partKey(t, was, "c1", RoleChunks), partKey(t, was, "laptop", RoleMount)
	yes := func(*Identity) error { return nil }
	addr := open(t, chunks, &Door{Chunks: yes, Key: chunks})
	thief, honest, laptop := calling(t, holder(t, Ring{was})), calling(t, holder(t, Ring{is, was})), calling(t, mount)
	ask := func(c *Caller, method, path string) error { _, err := both(t, c, method, addr, path); return err }
	for n, r := range []Ring{nil, {is, was}, {is}} {
		if r != nil {
			if new, err := chunks.Take(asks(t, r, chunks)); !new || err != nil {
				t.Fatal(new, err)
			}
		}
		for range 2 { // what was found out the first time holds
			if err := ask(thief, "POST", "/chunks/list"); (err == nil) != (n < 2) {
				t.Errorf("step %d: the old key: %v", n, err)
			}
			if err := ask(honest, "POST", "/chunks/list"); err != nil {
				t.Errorf("step %d: a master: %v", n, err)
			}
			if err := ask(laptop, "GET", "/chunk/x"); (err == nil) != (n < 2) {
				t.Errorf("step %d: a mount that didn't renew: %v", n, err)
			}
		}
	}
}

// A part that has taken the new key opens new connections, also with one Caller
// that is never without work: those from before stand for the old key.
func TestChangeRenewsConnections(t *testing.T) {
	was, is := NewClusterKey(), NewClusterKey()
	chunks, mount := partKey(t, was, "c1", RoleChunks), partKey(t, was, "laptop", RoleMount)
	addr := open(t, chunks, &Door{Chunks: func(*Identity) error { return nil }, Key: chunks})
	c := calling(t, mount)
	ask := func(step string) {
		t.Helper()
		for range 3 { // the later ones over what is kept
			if _, err := both(t, c, "GET", addr, "/chunk/x"); err != nil {
				t.Errorf("%s: %v", step, err)
			}
		}
	}
	take := func(r Ring, p *PartKey) {
		t.Helper()
		if new, err := p.Take(asks(t, r, p)); !new || err != nil {
			t.Fatal(new, err)
		}
	}
	ask("before")
	take(Ring{is, was}, mount)
	ask("the mount has both keys")
	take(Ring{is, was}, chunks)
	take(Ring{is}, chunks)
	ask("the chunk server has dropped the old one")
	take(Ring{is}, mount)
	ask("after")
}

// Take believes no more than it has to.
func TestTakeRefuses(t *testing.T) {
	was, is, other := NewClusterKey(), NewClusterKey(), NewClusterKey()
	fresh := func(r Ring) *PartKey { return ringKey(t, r, "laptop", RoleMount) }
	refused := func(what string, p *PartKey, a *Renewed) {
		t.Helper()
		had := p.Known()
		if new, err := p.Take(a); new || err == nil {
			t.Errorf("%s is taken", what)
		}
		if !slices.Equal(had, p.Known()) {
			t.Errorf("%s changed what it believes", what)
		}
	}
	p := fresh(Ring{is})
	refused("the old key again, as in an answer from before", p, asks(t, Ring{is, was}, p))
	refused("another cluster's", p, asks(t, Ring{other}, p))
	p = fresh(Ring{is, was})
	refused("one made by a holder of the old key", p, asks(t, Ring{other, was}, p))
	refused("only the old one", p, asks(t, Ring{was}, p))

	// The thief of an old key lists the new one, which it knows from the network.
	p = fresh(Ring{is, was})
	a, forged := asks(t, Ring{is}, p), asks(t, Ring{other, was}, p)
	bad := &Renewed{Made: &meta.KeyMade{Cert: forged.Made.Cert, Authority: forged.Made.Authority, Old: a.Made}, Proofs: [][]byte{forged.Proofs[0], a.Proofs[0]}}
	refused("a list put together from two", p, bad)
	refused("one with too few proofs", p, &Renewed{Made: a.Made})

	q := fresh(Ring{is, was})
	refused("the answer to another key", p, asks(t, Ring{is}, q))

	// The masters go by their records, and not by what is asked.
	k := &meta.Key{ID: p.ID, Name: "laptop", Roles: []string{"mount"}}
	if _, err := (Ring{is, was}).Renew(&Renew{Public: q.priv.Public().(ed25519.PublicKey)}, k); err == nil {
		t.Error("a certificate for a public key that isn't its own")
	}
	if s := p.Token(); !strings.HasPrefix(s, tokenTwo) {
		t.Error(s[:16])
	}
	if s := partKey(t, was, "x", RoleMount).Token(); !strings.HasPrefix(s, tokenStart) {
		t.Error("the form of a token changed", s[:16])
	}
	b := []byte(p.Token())
	for _, n := range []int{20, 60, 100, 110, 400, len(b) - 30} {
		if _, err := ParsePartKey(b[:n]); err == nil {
			t.Error("a token cut off at", n)
		}
	}
}
