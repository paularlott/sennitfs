// Command keys asks a cluster for what a limited key may not have, as a changed
// client could: see ../keys.sh.
//
//	keys try ADMIN.toml LIMITED.toml BUCKET PATH    a file the limited key may not see
//	keys foreign ADMIN.toml                         with certificates of others
//	keys members ADMIN.toml                         who the masters say is there
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

var bad int

func fail(format string, a ...any) { bad++; fmt.Printf("FAIL "+format+"\n", a...) }

func must(err error) {
	if err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
}

func dial(file string) (*wire.Remote, *client.Client) {
	c, err := app.Load(file)
	must(err)
	r, err := c.Remote()
	must(err)
	return r, client.New(client.Config{Cluster: r, Gateway: fmt.Sprint("keys-", os.Getpid(), file), Kind: "cli", Patience: 15 * time.Second})
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, admin := dial(os.Args[2])
	st, err := admin.Status(ctx)
	must(err)
	switch os.Args[1] {
	case "members":
		for _, m := range st.Members {
			fmt.Println(m.ID, m.Role, m.State)
		}
	case "foreign":
		foreign(ctx, st)
	case "try":
		i, err := admin.Path(ctx, os.Args[4], os.Args[5])
		must(err)
		r, cl := dial(os.Args[3])
		try(ctx, st, r.Caller, cl, os.Args[4], i)
	}
	if bad > 0 {
		os.Exit(1)
	}
}

func try(ctx context.Context, st *meta.Status, call *wire.Caller, cl *client.Client, bucket string, i *meta.Inode) {
	n := 0
	refused := func(what string, err error) {
		n++
		switch meta.CodeOf(err) {
		case meta.Denied, meta.Stale, meta.NoBucket, meta.NoEntry, meta.NotActive:
		default:
			fail("%s: %v", what, err)
		}
	}
	command := func(op string, body any) any { return meta.NewCommand(op, body) }
	query := func(name string, body any) any { return &meta.Query{Name: name, Body: meta.Encode(body)} }
	for _, m := range st.Masters {
		for path, l := range map[string][]any{
			"/log/append": {struct{}{}}, "/log/prepare": {struct{}{}}, "/master/takeover": {struct{}{}}, "/master/ping": {struct{}{}}, "/master/check": {struct{}{}},
			"/master/hello":  {&wire.Hello{Server: meta.Server{ID: "c1", Machine: "c1", Addr: "10.0.0.1:1"}}},
			"/master/change": {&wire.ChangeMasters{Remove: m.ID}},
			"/master/command": {
				command("key-new", &meta.NewKey{Name: "more", Roles: []string{"admin"}, Public: make([]byte, 32)}), command("key-allow", &meta.AllowKey{Name: "laptop"}),
				command("key-put", &meta.PutKey{Key: meta.Key{ID: "x", Name: "x", Roles: []string{"admin"}}}), command("key-revoke", &meta.RevokeKey{Name: "admin"}),
				command("user-new", &meta.NewUser{User: meta.User{Name: "x", Key: "x", Admin: true}, Secret: "x"}), command("user-put", struct{}{}),
				command("server-drain", &meta.DrainServer{ID: "c1", Drain: true}), command("bucket-delete", &meta.DeleteBucket{Name: bucket}), command("condemn", struct{}{}),
				command("remove-object", &meta.RemoveObject{Bucket: bucket, Path: i.Name}), command("init", struct{}{}),
			},
			"/master/query": {
				query("users", &meta.QUsers{}), query("keys", &meta.QKeys{}), query("balance", struct{}{}), query("signing-key", struct{}{}), query("inode", &meta.QInode{Ino: i.Ino}),
				query("pieces", &meta.QPieces{Ino: i.Ino, Count: 1}), query("bucket", &meta.QBucket{Name: bucket}), query("list", &meta.QList{Bucket: bucket}), query("path", &meta.QPath{Bucket: bucket, Path: i.Name}),
			},
		} {
			for _, x := range l {
				refused(fmt.Sprintf("%s %+v", path, x), call.Call(ctx, m.Addr, path, x, nil))
			}
		}
		for _, p := range []string{"/master/copy", "/log/snapshot", "//master/copy", "/master/../master/copy", "/master/copy/"} {
			r, err := call.Do(ctx, http.MethodGet, m.Addr, p, nil)
			if n++; err == nil {
				r.Body.Close()
				fail("GET %s was answered", p)
			}
		}
	}
	for _, s := range st.Servers {
		for path, x := range map[string]any{"/chunks/delete": &wire.DeleteChunks{Epoch: 1 << 60}, "/chunks/verify": &wire.Verify{}, "/chunks/pull": &wire.Pull{Epoch: 1 << 60}, "/chunks/list": &wire.ListChunks{Max: 9}} {
			refused(s.ID+" "+path, call.Call(ctx, s.Addr, path, x, nil))
		}
		if r, err := call.Do(ctx, http.MethodGet, s.Addr, "/copies", nil); err == nil {
			r.Body.Close()
			fail("%s shows its copies of the metadata", s.ID)
		}
	}
	// With a session, so that only its bucket can be why.
	mode := uint32(0777)
	for op, body := range map[string]any{
		"setattr": &meta.SetAttr{Ino: i.Ino, Attrs: meta.Attrs{Mode: &mode}}, "remove": &meta.Remove{Parent: i.Parent, Name: i.Name}, "truncate": &meta.Truncate{Ino: i.Ino},
		"make": &meta.Make{Parent: i.Parent, Name: "planted", Kind: meta.File}, "link": &meta.Link{Ino: i.Ino, Parent: i.Parent, Name: "planted"},
		"rename": &meta.Rename{FromParent: i.Parent, FromName: i.Name, ToParent: i.Parent, ToName: "gone"}, "discard": &meta.Discard{Ino: i.Ino},
		"put-object": &meta.PutObject{Bucket: bucket, Path: "planted"}, "copy-pieces": &meta.CopyPieces{From: i.Ino, To: i.Ino}, "hold": &meta.Hold{Dir: i.Parent}, "lock": &meta.TakeLock{Ino: i.Ino},
	} {
		refused(op, cl.Do(ctx, op, body, nil))
	}
	fmt.Printf("ok %d requests of a changed client are refused\n", n)
}

// foreign shows certificates that this cluster never made.
func foreign(ctx context.Context, st *meta.Status) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	must(err)
	other := wire.NewClusterKey()
	cert, authority, err := other.Sign(pub, "admin", []wire.Role{wire.RoleAdmin})
	must(err)
	signed, err := wire.NewPartKey(priv, cert, authority)
	must(err)
	root, err := other.Part()
	must(err)
	confs := map[string]*tls.Config{"no certificate": {}}
	for name, k := range map[string]*wire.PartKey{"a key of another cluster": signed, "another cluster key": root} {
		_, c, err := k.TLS()
		must(err)
		confs[name] = c
	}
	for name, c := range confs {
		c = c.Clone()
		c.InsecureSkipVerify, c.VerifyConnection, c.VerifyPeerCertificate = true, nil, nil // it doesn't care whom it talks to
		h := &http.Client{Transport: &http.Transport{TLSClientConfig: c}, Timeout: 5 * time.Second}
		for _, x := range [][2]string{{st.Masters[0].Addr, "/master/ping"}, {st.Masters[0].Addr, "/master/masters"}, {st.Servers[0].Addr, "/chunks/list"}} {
			r, err := h.Post("https://"+x[0]+x[1], "", bytes.NewReader(meta.Encode(struct{}{})))
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if r.StatusCode < 400 {
				fail("%s: %s answered %q", name, x[1], b)
			}
		}
	}
	if bad == 0 {
		fmt.Println("ok certificates of others are refused")
	}
}
