package master_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

func (l *lab) newKey(name string, role wire.Role, limited bool, g ...meta.Grant) *wire.PartKey {
	l.t.Helper()
	c := l.client("keys")
	p, err := wire.NewKey(l.t.Context(), &meta.NewKey{Name: name, Roles: []string{string(role)}, Limited: limited, Grants: g}, c.Do)
	if err != nil {
		l.t.Fatal(name, err)
	}
	return p
}

// putIn stores a file in a bucket.
func putIn(ctx context.Context, c *client.Client, bucket, path, content string) error {
	b, err := c.Bucket(ctx, bucket)
	if err != nil {
		return err
	}
	x, err := c.Build(ctx, b, strings.NewReader(content), false)
	if err != nil {
		return err
	}
	_, err = c.Put(ctx, &meta.PutObject{Bucket: bucket, Path: path}, x)
	return err
}

func getFrom(ctx context.Context, c *client.Client, bucket, path string) (string, error) {
	i, err := c.Path(ctx, bucket, path)
	if err != nil {
		return "", err
	}
	b := make([]byte, i.Size)
	_, _, err = c.ReadAt(ctx, i.Ino, b, 0)
	if err != nil && err.Error() == "EOF" {
		err = nil
	}
	return string(b), err
}

// A cluster in which every part has a key of its own, and what a stolen one is
// good for.
func TestKeys(t *testing.T) {
	t.Parallel()
	l := newLab(t, 3, 0)
	root := l.client("root")
	ctx := t.Context()
	if _, err := root.CreateBucket(ctx, &meta.CreateBucket{Name: "early", Copies: 1}); err != nil {
		t.Fatal(err)
	}
	stops := map[string]func(){}
	addrs := map[string]string{}
	for _, n := range []string{"c1", "c2"} {
		addrs[n], stops[n] = l.chunk(n, l.newKey(n, wire.RoleChunks, false))
	}
	up := func() (n int) {
		if s, err := root.Status(ctx); err == nil {
			for _, x := range s.Servers {
				if x.Up {
					n++
				}
			}
		}
		return n
	}
	l.wait("the chunk servers", func() bool { return up() == 2 })
	for _, b := range []string{"mine", "readonly", "other"} {
		if _, err := root.CreateBucket(ctx, &meta.CreateBucket{Name: b, Copies: 2}); err != nil {
			t.Fatal(err)
		}
		if err := putIn(ctx, root, b, "file", "content of "+b); err != nil {
			t.Fatal(err)
		}
	}

	laptop := l.newKey("laptop", wire.RoleMount, true, meta.Grant{Bucket: "mine", Write: true}, meta.Grant{Bucket: "readonly"})
	c := l.clientAs("root", laptop) // the name of another's session
	if err := putIn(ctx, c, "mine", "new", "written with a limited key"); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"mine", "readonly"} {
		if s, err := getFrom(ctx, c, b, "file"); err != nil || s != "content of "+b {
			t.Errorf("%s: %q, %v", b, s, err)
		}
	}
	if _, err := getFrom(ctx, c, "other", "file"); meta.CodeOf(err) != meta.NoBucket {
		t.Error("another bucket:", err)
	}
	if err := putIn(ctx, c, "readonly", "new", "x"); meta.CodeOf(err) != meta.Denied {
		t.Error("written to one for reading:", err)
	}
	mineB, _ := root.Bucket(ctx, "mine")
	roB, _ := root.Bucket(ctx, "readonly")
	keeps := client.New(client.Config{Cluster: l.remoteAs(laptop), Gateway: "keeps", Kind: "test", Remember: 1 << 20, Logger: l.log})
	defer keeps.Close()
	l.wait("a client to know what it may only read", func() bool {
		_, err := getFrom(ctx, keeps, "mine", "file")
		return err == nil && keeps.ReadOnly(roB.ID) && !keeps.ReadOnly(mineB.ID)
	})
	if bs, err := c.Buckets(ctx); err != nil || len(bs) != 2 {
		t.Errorf("buckets: %v, %v", bs, err)
	}
	if err := putIn(ctx, root, "other", "again", "the other session goes on"); err != nil {
		t.Error(err)
	}

	// What a changed client can send with the same key.
	call := l.callerAs(laptop)
	active := func() string {
		s, err := root.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range s.Masters {
			if m.Mode == "active" {
				return m.Addr
			}
		}
		t.Fatal("no master is active")
		return ""
	}()
	secret, err := root.Path(ctx, "other", "file")
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		addr, path string
		in         any
	}{
		{active, "/log/append", struct{}{}}, {active, "/log/prepare", struct{}{}}, {active, "/master/takeover", struct{}{}}, {active, "/master/hello", &wire.Hello{Server: meta.Server{ID: "c1", Machine: "x"}}},
		{active, "/master/change", &wire.ChangeMasters{Remove: "m1"}}, {active, "/master/check", struct{}{}}, {active, "/master/damaged", &wire.QDamaged{Max: 10}}, {active, "/master/ping", struct{}{}},
		{addrs["c1"], "/chunks/delete", &wire.DeleteChunks{Epoch: 99}}, {addrs["c1"], "/chunks/list", &wire.ListChunks{Max: 10}},
		{addrs["c1"], "/chunks/verify", &wire.Verify{}}, {addrs["c1"], "/chunks/pull", &wire.Pull{Epoch: 99}},
		{active, "/master/command", meta.NewCommand("key-new", &meta.NewKey{Name: "more", Roles: []string{"admin"}})},
		{active, "/master/command", meta.NewCommand("key-allow", &meta.AllowKey{Name: "laptop"})},
		{active, "/master/command", meta.NewCommand("user-new", &meta.NewUser{User: meta.User{Name: "x", Key: "x", Admin: true}, Secret: "x"})},
		{active, "/master/command", meta.NewCommand("server-drain", &meta.DrainServer{ID: "c1", Drain: true})},
		{active, "/master/query", &meta.Query{Name: "users"}}, {active, "/master/query", &meta.Query{Name: "balance"}}, {active, "/master/query", &meta.Query{Name: "signing-key"}},
		{active, "/master/query", &meta.Query{Name: "inode", Body: meta.Encode(&meta.QInode{Ino: secret.Ino})}},
		{active, "/master/query", &meta.Query{Name: "pieces", Body: meta.Encode(&meta.QPieces{Ino: secret.Ino, Count: 1})}},
	} {
		if err := call.Call(ctx, x.addr, x.path, x.in, nil); meta.CodeOf(err) != meta.Denied && meta.CodeOf(err) != meta.Stale {
			t.Errorf("%s %+v: %v", x.path, x.in, err)
		}
	}
	for _, x := range [][2]string{{active, "/master/copy"}, {active, "/log/snapshot"}, {addrs["c1"], "/copies"}, {addrs["c1"], "/copies/sennit-20260101T000000Z.copy"}} {
		if r, err := call.Do(ctx, http.MethodGet, x[0], x[1], nil); meta.CodeOf(err) != meta.Denied {
			t.Errorf("GET %s: %v", x[1], err)
			if err == nil {
				r.Body.Close()
			}
		}
	}
	if err := call.Call(ctx, addrs["c1"], "/master/masters", struct{}{}, nil); err == nil {
		t.Error("a chunk server was taken for a master")
	}

	// Made up receipts for content that another bucket has as well.
	shared := "content of other"
	h := meta.Hash(chunkstore.Sum([]byte(shared)))
	mine, err := root.Path(ctx, "mine", "file")
	if err != nil {
		t.Fatal(err)
	}
	at := func() (out []meta.Copy) {
		var r meta.PiecesReply
		if err := root.Query(ctx, "pieces", &meta.QPieces{Ino: secret.Ino, Count: 1}, &r); err != nil {
			t.Fatal(err)
		}
		return r.Places[0].Copies
	}
	before := at()
	disks := map[string]string{}
	for _, x := range before {
		disks[x.Server] = x.Disk
	}
	fake := func(n string) meta.Receipt {
		r := meta.Receipt{Hash: h, Copy: meta.Copy{Server: n, Disk: disks[n]}, Size: uint32(len(shared)), At: time.Now().UnixNano(), Proof: make([]byte, 16)}
		rand.Read(r.Copy.Stamp[:])
		return r
	}
	// Also for a key that is for all buckets.
	everywhere := l.newKey("everywhere", wire.RoleNFS, false)
	for n, key := range []*wire.PartKey{laptop, everywhere} {
		c, before := l.clientAs(fmt.Sprint("patching", n), key), at()
		patch := &meta.Patch{Ino: mine.Ino, Ticket: time.Now().UnixNano(), Receipts: []meta.Receipt{fake("c1"), fake("c2")},
			Swaps: []meta.Swap{{Idx: uint64(5 + n), New: h, Size: uint32(len(shared))}}, GrowTo: uint64(6+n) << 20}
		if err := c.Do(ctx, "patch", patch, nil); meta.CodeOf(err) != meta.NeedChunks {
			t.Error("with made up receipts:", err)
		}
		if now := at(); !slices.Equal(now, before) {
			t.Errorf("the copies of another bucket's chunk were %v and are %v", before, now)
		}
		// A real one counts, but not when it says something else.
		real, err := l.remoteAs(key).PutChunk(ctx, meta.Address{ID: "c1", Addr: addrs["c1"]}, h, []byte(shared), nil)
		if err != nil || len(real.Proof) == 0 {
			t.Fatalf("%+v, %v", real, err)
		}
		patch.Receipts = []meta.Receipt{real}
		patch.Receipts[0].Copy.Server = "c2"
		if err := c.Do(ctx, "patch", patch, nil); meta.CodeOf(err) != meta.NeedChunks {
			t.Error("with a receipt for another server:", err)
		}
		patch.Receipts[0].Copy.Server = "c1"
		if err := c.Do(ctx, "patch", patch, nil); err != nil {
			t.Error("with a real receipt:", err)
		}
		// Asked for again when a receipt is too old by now, it gets the first
		// answer, and isn't refused as if it hadn't been made.
		call := l.callerAs(key)
		send := func(c *meta.Command) (r meta.Reply) {
			t.Helper()
			if err := call.Call(ctx, active, "/master/command", c, &r); err != nil {
				return meta.Reply{Err: &meta.Error{Code: meta.CodeOf(err), Text: "refused by itself"}}
			}
			return r
		}
		var ses meta.Session
		if err := meta.Decode(send(meta.NewCommand("session-open", &meta.OpenSession{Gateway: fmt.Sprint("again", n), Kind: "test"})).Body, &ses); err != nil {
			t.Fatal(err)
		}
		once := &meta.Make{Parent: mine.Parent, Name: fmt.Sprint("once", n), Kind: meta.File, Ticket: time.Now().UnixNano(), Receipts: []meta.Receipt{real},
			Swaps: []meta.Swap{{New: h, Size: uint32(len(shared))}}}
		cmd := meta.NewCommand("make", once)
		cmd.Session, cmd.Seq = ses.ID, 1
		first := send(cmd)
		if first.Err != nil {
			t.Fatal(first.Err)
		}
		once.Receipts[0].Proof = make([]byte, 16)
		cmd = meta.NewCommand("make", once)
		cmd.Session, cmd.Seq, cmd.Again = ses.ID, 1, true
		if r := send(cmd); r.Err != nil || !bytes.Equal(r.Body, first.Body) {
			t.Error("asked again:", r.Err)
		}
		// And if it wasn't made, the bad receipts don't count.
		none := meta.Hash{byte(n), 1}
		once.Name, once.Swaps[0].New, once.Receipts[0].Hash = "never", none, none
		cmd = meta.NewCommand("make", once)
		cmd.Session, cmd.Seq, cmd.Again = ses.ID, 2, true
		if r := send(cmd); r.Err == nil || r.Err.Code != meta.NeedChunks || r.Err.Text == "refused by itself" {
			t.Error("asked again without having been made:", r.Err)
		}
	}

	remote := l.remoteAs(laptop)

	// A watcher is told nothing of other buckets, and can't be another.
	watch := func(call *wire.Caller, w *meta.Watch) (*meta.Watched, error) {
		out := &meta.Watched{}
		return out, call.Call(ctx, active, "/master/watch", w, out)
	}
	first, err := watch(call, &meta.Watch{})
	if err != nil {
		t.Fatal(err)
	}
	w := &meta.Watch{ID: first.ID}
	theirs, err := watch(l.caller(), &meta.Watch{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := watch(call, &meta.Watch{ID: theirs.ID, Leave: true}); meta.CodeOf(err) != meta.NoWatcher {
		t.Error("another's watcher:", err)
	}
	if err := call.Call(ctx, active, "/master/query", &meta.Query{Name: "info", Body: meta.Encode(&meta.QInfo{}), Watcher: theirs.ID, Leased: true}, nil); meta.CodeOf(err) != meta.Denied {
		t.Error("asked as another watcher:", err)
	}
	go putIn(ctx, root, "other", "hidden-name", "x")
	go putIn(ctx, root, "mine", "shown-name", "x")
	names := ""
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && !strings.Contains(names, "shown-name"); {
		r, err := watch(call, w)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range r.Touched {
			w.Ack = x.Index
			for _, k := range x.Keys {
				_, ino, name := meta.ParseKey(k)
				names += " " + name
				if ino == secret.Parent {
					t.Error("told of another bucket's folder")
				}
			}
		}
		w = &meta.Watch{ID: r.ID, Ack: w.Ack}
	}
	if !strings.Contains(names, "shown-name") || strings.Contains(names, "hidden-name") {
		t.Errorf("told of:%s", names)
	}

	// Those with keys of their own are shown, although gossip doesn't know them.
	s, err := root.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var there []string
	for _, x := range s.Members {
		there = append(there, x.ID+" "+x.Role)
	}
	if !slices.Contains(there, "c1 chunks") || !slices.Contains(there, "root test") {
		t.Errorf("members: %v", there)
	}

	// A chunk server is only who its key says.
	hello := &wire.Hello{Instance: "x", Server: meta.Server{ID: "c2", Machine: "x", Addr: "x"}}
	if err := l.callerAs(l.newKey("c3", wire.RoleChunks, false)).Call(ctx, active, "/master/hello", hello, nil); meta.CodeOf(err) != meta.Denied {
		t.Error("c3 says it is c2:", err)
	}

	// Another master knows the keys, and whose sessions there are.
	for i, p := range l.peers {
		if p.Addr == active {
			l.stop(i)
		}
	}
	if err := putIn(ctx, c, "mine", "after", "with another master"); err != nil {
		t.Error("after a master failed:", err)
	}
	if err := putIn(ctx, c, "readonly", "after", "x"); meta.CodeOf(err) != meta.Denied {
		t.Error("after a master failed, written to one for reading:", err)
	}

	// Rights change at once.
	if err := root.Do(ctx, "key-allow", &meta.AllowKey{Name: "laptop", Limited: true, Grants: []meta.Grant{{Bucket: "readonly", Write: true}}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := putIn(ctx, c, "readonly", "allowed", "x"); err != nil {
		t.Error("after it was allowed:", err)
	}
	if _, err := getFrom(ctx, c, "mine", "file"); meta.CodeOf(err) != meta.NoBucket {
		t.Error("after it wasn't any more:", err)
	}

	// Revoked, it is good for nothing: at once with the masters, soon with chunk
	// servers.
	if _, err := remote.GetChunk(ctx, meta.Address{ID: "c1", Addr: addrs["c1"]}, h); err != nil {
		t.Error("knowing the hash is the right to read it:", err)
	}
	if err := root.Do(ctx, "key-revoke", &meta.RevokeKey{Name: "laptop"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := getFrom(ctx, c, "readonly", "file"); meta.CodeOf(err) != meta.Denied {
		t.Error("revoked:", err)
	}
	began := time.Now()
	l.wait("the chunk servers to refuse it", func() bool {
		_, err1 := remote.GetChunk(ctx, meta.Address{ID: "c1", Addr: addrs["c1"]}, h)
		_, err2 := remote.PutChunk(ctx, meta.Address{ID: "c2", Addr: addrs["c2"]}, h, []byte(shared), nil)
		return meta.CodeOf(err1) == meta.Denied && meta.CodeOf(err2) == meta.Denied
	})
	if d := time.Since(began); d > 3*time.Second {
		t.Error("that took", d)
	}
	if err := root.Do(ctx, "key-revoke", &meta.RevokeKey{Name: "c2"}, nil); err != nil {
		t.Fatal(err)
	}
	l.wait("the chunk server to be out", func() bool { return up() == 1 })
}

// A user's token has the user's buckets, whatever they are at the time.
func TestToken(t *testing.T) {
	t.Parallel()
	l := newLab(t, 3, 0)
	root := l.client("root")
	ctx := t.Context()
	for _, n := range []string{"c1", "c2"} {
		l.chunk(n, l.newKey(n, wire.RoleChunks, false))
	}
	l.wait("the chunk servers", func() bool {
		s, err := root.Status(ctx)
		return err == nil && len(s.Servers) == 2 && s.Servers[0].Up && s.Servers[1].Up
	})
	for _, b := range []string{"mine", "readonly", "other"} {
		if _, err := root.CreateBucket(ctx, &meta.CreateBucket{Name: b, Copies: 2}); err != nil {
			t.Fatal(err)
		}
		if err := putIn(ctx, root, b, "file", "content of "+b); err != nil {
			t.Fatal(err)
		}
	}
	n, err := root.PutAccount(ctx, meta.User{Name: "ann", UI: meta.UIRead, Mounts: []meta.Grant{{Bucket: "mine", Write: true}, {Bucket: "readonly"}}}, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	u := n.User
	made := 0
	token := func(control bool) *client.Client {
		t.Helper()
		made++
		if u.Control != control {
			u.Control = control
			if _, err := root.PutUser(ctx, u, ""); err != nil {
				t.Fatal(err)
			}
		}
		// Made with the key of a web UI, and read back from the text.
		ui := l.clientAs("ui", l.newKey(fmt.Sprint("ui-", made), wire.RoleUI, false))
		p, err := wire.NewToken(ctx, u.Key, ui.Do)
		if err == nil {
			p, err = wire.ParsePartKey([]byte(p.Token()))
		}
		if err != nil {
			t.Fatal(err)
		}
		return l.clientAs("ann", p)
	}
	// can says what a client can do with a bucket: nothing, read, or write.
	can := func(c *client.Client, bucket string) string {
		t.Helper()
		if s, err := getFrom(ctx, c, bucket, "file"); meta.CodeOf(err) == meta.NoBucket || meta.CodeOf(err) == meta.Denied {
			return "nothing"
		} else if err != nil || s != "content of "+bucket {
			t.Fatalf("%s: %q %v", bucket, s, err)
		}
		if err := putIn(ctx, c, bucket, "new", "x"); meta.CodeOf(err) == meta.Denied {
			return "read"
		} else if err != nil {
			t.Fatal(bucket, err)
		}
		return "write"
	}
	all := func(c *client.Client) string {
		return can(c, "mine") + " " + can(c, "readonly") + " " + can(c, "other")
	}
	c := token(false)
	if s := all(c); s != "write read nothing" {
		t.Error(s)
	}
	refused := func(c *client.Client) {
		t.Helper()
		_, err1 := c.Users(ctx)
		err2 := c.Do(ctx, "server-drain", &meta.DrainServer{ID: "c1", Drain: true}, nil)
		_, err3 := wire.NewToken(ctx, u.Key, c.Do)
		_, err4 := c.CreateBucket(ctx, &meta.CreateBucket{Name: "made", Copies: 1})
		_, err5 := c.Login(ctx, "ann", n.Password)
		for _, err := range []error{err1, err2, err3, err4, err5} {
			if meta.CodeOf(err) != meta.Denied {
				t.Error("a mount's token did it:", err)
			}
		}
	}
	refused(c)
	change := func(admin bool, g ...meta.Grant) {
		t.Helper()
		u.Admin, u.Mounts = admin, g
		if _, err := root.PutUser(ctx, u, ""); err != nil {
			t.Fatal(err)
		}
	}
	for want, fn := range map[string]func(){
		"nothing write read":      func() { change(false, meta.Grant{Bucket: "readonly", Write: true}, meta.Grant{Bucket: "other"}) },
		"read write read":         func() { change(false, meta.Grant{Bucket: "readonly", Write: true}, meta.Grant{Bucket: "*"}) },
		"write write write":       func() { change(false, meta.Grant{Bucket: "*", Write: true}) },
		"nothing nothing nothing": func() { change(false, meta.Grant{Bucket: "nowhere"}) },
	} {
		if fn(); all(c) != want {
			t.Errorf("%s, want %s", all(c), want)
		}
	}
	change(true) // of S3, which isn't of the cluster
	if s := all(c); s != "write write write" {
		t.Error(s)
	}
	refused(c)
	if got, err := root.Login(ctx, "ann", n.Password); err != nil || got.Key != u.Key || got.Secret != nil || got.Password != nil {
		t.Errorf("a password that wasn't given again: %+v %v", got, err)
	}
	if _, err := root.Login(ctx, "ann", n.Password+"x"); meta.CodeOf(err) != meta.Denied {
		t.Error(err)
	}

	// A token for control looks after the cluster, and is held to the buckets with
	// files all the same. The one before is over.
	change(false, meta.Grant{Bucket: "mine"})
	x := token(true)
	if s := all(x); s != "read nothing nothing" {
		t.Error(s)
	}
	if s := all(c); s != "nothing nothing nothing" {
		t.Error("the token before:", s)
	}
	if us, err := x.Users(ctx); err != nil || len(us) != 1 || us[0].Token != meta.TokenControl || us[0].Password != nil || us[0].Secret != nil {
		t.Errorf("%+v %v", us, err)
	}
	if _, err := x.CreateBucket(ctx, &meta.CreateBucket{Name: "made", Copies: 1}); err != nil {
		t.Error(err)
	}
	if s, err := x.Status(ctx); err != nil || len(s.Masters) != 3 {
		t.Error("status:", s, err)
	}
	if err := root.Do(ctx, "key-allow", &meta.AllowKey{Name: meta.TokenName(u.Key)}, nil); meta.CodeOf(err) != meta.Invalid {
		t.Error("its buckets are the user's:", err)
	}
	// Without the right the token is over, not only less.
	u.Control = false
	if _, err := root.PutUser(ctx, u, ""); err != nil {
		t.Fatal(err)
	}
	if s := all(x); s != "nothing nothing nothing" {
		t.Error("control was taken away:", s)
	}
	x = token(false)
	if s := all(x); s != "read nothing nothing" {
		t.Error(s)
	}
	if _, err := x.CreateBucket(ctx, &meta.CreateBucket{Name: "made2", Copies: 1}); meta.CodeOf(err) != meta.Denied {
		t.Error("a token without control makes buckets:", err)
	}
	if err := root.DeleteUser(ctx, u.Key); err != nil {
		t.Fatal(err)
	}
	if s := all(x); s != "nothing nothing nothing" {
		t.Error("without the user:", s)
	}
	var ks []*meta.Key
	if err := root.Query(ctx, "keys", &meta.QKeys{}, &ks); err != nil || slices.ContainsFunc(ks, func(k *meta.Key) bool { return k.User != "" }) {
		t.Error("the key is left:", err)
	}
}

// A chunk server that can't reach a master goes on with the keys it knew.
func TestKeysWithoutMasters(t *testing.T) {
	t.Parallel()
	l := newLab(t, 1, 0)
	key := l.newKey("c1", wire.RoleChunks, false)
	addr, stop := l.chunk("c1", key)
	good, bad := l.newKey("gate", wire.RoleS3, false), l.newKey("lost", wire.RoleS3, false)
	h := meta.Hash(chunkstore.Sum([]byte("x")))
	put := func(p *wire.PartKey, addr string) error {
		_, err := l.remoteAs(p).PutChunk(t.Context(), meta.Address{ID: "c1", Addr: addr}, h, []byte("x"), nil)
		return err
	}
	if err := errors.Join(put(good, addr), put(bad, addr)); err != nil {
		t.Fatal(err)
	}
	if err := l.client("root").Do(t.Context(), "key-revoke", &meta.RevokeKey{Name: "lost"}, nil); err != nil {
		t.Fatal(err)
	}
	l.wait("the revoked key to be refused", func() bool { return meta.CodeOf(put(bad, addr)) == meta.Denied })
	l.stop(0)
	stop()
	addr, _ = l.chunk("c1", key)
	if err := put(good, addr); err != nil {
		t.Error("without a master:", err)
	}
	if err := put(bad, addr); meta.CodeOf(err) != meta.Denied {
		t.Error("a revoked key without a master:", err)
	}
}
