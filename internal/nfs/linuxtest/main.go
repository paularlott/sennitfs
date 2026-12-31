// Command linuxtest serves a cluster in memory through two NFS servers, for
// run.sh to mount with Linux's own client, or with "fuse" mounts it at /a, /b
// and /root1 by itself.
//
// SIGUSR1 ends the first server's session behind its back, as the masters do
// with one that has been away. SIGTERM closes all and checks the cluster.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/clienttest"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/nfs"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "FAILED:", err)
		os.Exit(1)
	}
}

func run() error {
	dir, err := os.MkdirTemp("", "sennit")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	k, err := clienttest.New(dir, 3, 1<<20)
	if err != nil {
		return err
	}
	fuse := len(os.Args) > 1 && os.Args[1] == "fuse"
	var servers [2]*nfs.Server
	var clients [2]*client.Client
	for n := range servers {
		if fuse {
			clients[n] = k.Client(fmt.Sprint("client", n+1))
			continue
		}
		log := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("server", n+1)
		clients[n] = client.New(client.Config{Cluster: k, Gateway: fmt.Sprintf("nfs%d", n+1), Kind: "nfs", Logger: log,
			OnSessionLost: func() { servers[n].SessionLost() }})
		if servers[n], err = nfs.Start(clients[n], nfs.Options{Listen: fmt.Sprintf("127.0.0.1:%d", 20491+n), Logger: log}); err != nil {
			return err
		}
	}
	for _, b := range []string{"files", "other"} {
		if _, err := clients[0].CreateBucket(context.Background(), &meta.CreateBucket{Name: b, Copies: 2, DirMode: 0777}); err != nil {
			return err
		}
	}
	var mounts []*nfs.Mount
	var theirs []*client.Client
	if fuse {
		for n, at := range []string{"/a", "/b", "/root1"} {
			os.MkdirAll(at, 0755)
			log := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("mount", at)
			o := nfs.MountOptions{At: at, Path: "files", Logger: log}
			if n == 2 {
				o.Path = ""
			}
			m, cl, err := nfs.StartMount(client.Config{Cluster: k, Gateway: fmt.Sprintf("nfs%d", n+1), Kind: "mount", Logger: log, Remember: 64 << 20}, o)
			if err != nil {
				return err
			}
			mounts, theirs = append(mounts, m), append(theirs, cl)
		}
	}
	fmt.Println("ready")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGUSR1, syscall.SIGTERM, syscall.SIGINT)
	for s := range sig {
		if s != syscall.SIGUSR1 {
			break
		}
		var id uint64
		if err := k.State.View(func(v *meta.View) error {
			for _, s := range v.Sessions() {
				if s.Gateway == "nfs1" {
					id = s.ID
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if _, err := k.Command(context.Background(), meta.NewCommand("session-end", &meta.EndSession{ID: id})); err != nil {
			return err
		}
		fmt.Println("ended session", id)
	}
	for n, m := range mounts {
		if err := m.Close(); err != nil {
			return err
		}
		theirs[n].Close()
	}
	for n := range servers {
		if servers[n] != nil {
			if err := servers[n].Close(); err != nil {
				return err
			}
		}
		clients[n].Close()
	}
	if p := k.Check(); len(p) > 0 {
		return fmt.Errorf("the state contradicts itself: %q", p)
	}
	fmt.Println("the cluster's state is sound")
	return nil
}
