package master_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// A cluster gets another cluster key while files are written and read, by parts
// with keys of their own. At the end the old key is good for nothing.
func TestChangeClusterKey(t *testing.T) {
	t.Parallel()
	l := newLab(t, 3, 0)
	ctx := t.Context()
	keys := map[string]*wire.PartKey{}
	for _, n := range []string{"c1", "c2"} {
		keys[n] = l.newKey(n, wire.RoleChunks, false)
		l.chunk(n, keys[n])
	}
	keys["gate"] = l.newKey("gate", wire.RoleS3, false)
	late := l.newKey("late", wire.RoleMount, false)
	c := l.clientAs("gate", keys["gate"])
	if _, err := c.CreateBucket(ctx, &meta.CreateBucket{Name: "files", Copies: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.client("setup").PutUser(ctx, meta.User{Name: "ann", Key: "ann"}, "her secret"); err != nil {
		t.Fatal(err)
	}
	sign := func(user string) string {
		t.Helper()
		k, err := c.SigningKey(ctx, &meta.QSigningKey{AccessKey: user, Date: "20261230", Region: "r", Service: "s3"})
		if err != nil {
			t.Fatal(user, err)
		}
		return string(k.Key)
	}
	ann := sign("ann")
	oldCopy := l.copy(1)

	stop, wrote := make(chan struct{}), 0
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := putIn(ctx, c, "files", fmt.Sprint("n", wrote), fmt.Sprint("content ", wrote)); err != nil {
				t.Errorf("file %d: %v", wrote, err)
				return
			}
			wrote++
			time.Sleep(5 * time.Millisecond)
		}
	})
	finish := sync.OnceFunc(func() { close(stop); wg.Wait() })
	defer finish()

	was, is := l.key, wire.NewClusterKey()
	status := func(p *wire.PartKey) *meta.Status {
		t.Helper()
		x := client.New(client.Config{Cluster: l.remoteAs(p), Gateway: "status", Kind: "test", Patience: 20 * time.Second})
		defer x.Close()
		s, err := x.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	restart := func(r wire.Ring, only ...int) {
		t.Helper()
		for _, i := range only {
			l.stop(i)
			l.rings[i] = r
			l.start(i)
			l.wait("the master to be back", func() bool {
				var s struct{ Mode string }
				return l.callerAs(l.holder(r)).Call(ctx, l.peers[i].Addr, "/master/ping", nil, &s) == nil && (s.Mode == "active" || s.Mode == "following") && l.active() >= 0
			})
		}
	}
	renew := func(p *wire.PartKey, failed string) (new bool, err error) {
		q := p.Renewal()
		q.Failed = failed
		var a wire.Renewed
		if err := l.remoteAs(p).Ask(ctx, "/master/renew", q, &a); err != nil {
			return false, err
		}
		return p.Take(&a)
	}
	l.rings = map[int]wire.Ring{}
	both := wire.Ring{is, was}
	restart(both, 0, 1)
	// Two of three have it: nothing may depend on it yet.
	if _, err := l.client("setup").PutUser(ctx, meta.User{Name: "bob", Key: "bob"}, "bob's secret"); err != nil {
		t.Fatal(err)
	}
	bob := sign("bob")
	third := l.masters[2].m
	l.wait("the third master to have bob", func() bool {
		s := l.remote()
		var x struct{ Applied uint64 }
		a := l.active()
		return a >= 0 && s != nil && third.Node().Status().Applied >= l.masters[a].m.Node().Status().Applied && l.caller().Call(ctx, l.peers[2].Addr, "/master/ping", nil, &x) == nil
	})
	restart(both, 2)
	l.wait("the secrets to be encrypted with the new key", func() bool { k := status(l.holder(both)).KeyChange; return k != nil && k.Secrets == 0 && k.Level })
	if sign("ann") != ann || sign("bob") != bob {
		t.Error("the secrets aren't what they were")
	}
	k := status(l.holder(both)).KeyChange
	if k.Done() || len(k.Without) > 0 || len(k.Parts) != 4 || k.New != is.ID() || k.Old != was.ID() {
		t.Errorf("%+v", k)
	}

	for _, n := range []string{"c1", "c2", "gate"} {
		if new, err := renew(keys[n], ""); !new || err != nil {
			t.Fatal(n, new, err)
		}
	}
	// It counts once the part has said that its file has it too.
	if n := len(status(l.holder(both)).KeyChange.Parts); n != 4 {
		t.Error("parts that may not have saved it count:", n)
	}
	for _, n := range []string{"c1", "c2"} {
		if _, err := renew(keys[n], ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := renew(keys["gate"], "read-only file system"); err != nil {
		t.Fatal(err)
	}
	k = status(l.holder(both)).KeyChange
	if len(k.Parts) != 2 || !strings.Contains(strings.Join(k.Parts, "\n"), "the key gate (its file can't be written: read-only file system)") || !slices.Contains(k.Parts, "the key late") {
		t.Errorf("%q", k.Parts)
	}
	if _, err := renew(keys["gate"], ""); err != nil {
		t.Fatal(err)
	}
	setup := l.clientAs("setup", l.holder(both))
	if err := setup.Do(ctx, "key-revoke", &meta.RevokeKey{Name: "late"}, nil); err != nil {
		t.Fatal(err)
	}
	if k = status(l.holder(both)).KeyChange; !k.Done() || len(k.Left()) > 0 {
		t.Errorf("not done: %q", k.Left())
	}
	// A key made now is good before and after.
	fresh, err := wire.NewKey(ctx, &meta.NewKey{Name: "fresh", Roles: []string{"mount"}}, setup.Do)
	if err != nil {
		t.Fatal(err)
	}
	if k = status(l.holder(both)).KeyChange; !k.Done() {
		t.Errorf("a new key counts as an old one: %q", k.Left())
	}

	after := wire.Ring{is}
	restart(after, 0, 1, 2)
	for _, n := range []string{"c1", "c2", "gate"} {
		if new, err := renew(keys[n], ""); !new || err != nil {
			t.Fatal(n, new, err)
		}
	}
	finish()
	if wrote < 20 {
		t.Error("too few files to say anything:", wrote)
	}
	for n := range wrote {
		if s, err := getFrom(ctx, c, "files", fmt.Sprint("n", n)); err != nil || s != fmt.Sprint("content ", n) {
			t.Errorf("file %d: %q %v", n, s, err)
		}
	}
	if sign("ann") != ann || sign("bob") != bob {
		t.Error("the secrets aren't what they were")
	}
	if s := status(fresh); s.KeyChange != nil || !slices.Equal(s.ClusterKeys, after.IDs()) {
		t.Errorf("%+v", s.KeyChange)
	}
	for what, p := range map[string]*wire.PartKey{"the old cluster key": l.holder(wire.Ring{was}), "a part that missed it": late} {
		for _, addr := range []string{l.peers[0].Addr, l.peers[1].Addr, l.peers[2].Addr} {
			one, cancel := context.WithTimeout(ctx, 5*time.Second)
			if err := l.callerAs(p).Call(one, addr, "/master/masters", nil, nil); err == nil {
				t.Error("let in with", what)
			}
			cancel()
		}
	}
	// The copy from before opens with the old key, alone or below the new one.
	for _, x := range []struct {
		r  wire.Ring
		ok bool
	}{{wire.Ring{was}, true}, {both, true}, {after, false}} {
		if _, err := master.CheckCopy(oldCopy, x.r); (err == nil) != x.ok {
			t.Error("the copy from before:", err)
		}
	}
	if _, err := os.Stat(filepath.Join(l.dir, "copy")); err != nil {
		t.Error(err)
	}
}
