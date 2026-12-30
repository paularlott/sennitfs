package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/wire"
)

var devCommand = &cli.Command{
	Name:  "dev",
	Usage: "Start a whole cluster on this machine, to try it",
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "dir", DefaultValue: ".dev", Usage: "folder for its data, logs and configurations"},
		&cli.BoolFlag{Name: "single", Usage: "one process with one of each part, instead of the numbers below. Its folder is .dev-single unless given"},
		&cli.IntFlag{Name: "masters", DefaultValue: 3, Usage: "masters"},
		&cli.IntFlag{Name: "chunks", DefaultValue: 4, Usage: "chunk servers"},
		&cli.IntFlag{Name: "disks", DefaultValue: 2, Usage: "disks of each chunk server (folders, here)"},
		&cli.IntFlag{Name: "s3", DefaultValue: 2, Usage: "S3 servers"},
		&cli.IntFlag{Name: "nfs", DefaultValue: 2, Usage: "NFS servers"},
		&cli.IntFlag{Name: "port", DefaultValue: 7700, Usage: "first port"},
	},
	Run: dev,
}

// dev runs a cluster of separate processes on this machine.
func dev(ctx context.Context, cmd *cli.Command) error {
	masters, chunks, disks := cmd.GetInt("masters"), cmd.GetInt("chunks"), cmd.GetInt("disks")
	s3, nfs, port := cmd.GetInt("s3"), cmd.GetInt("nfs"), cmd.GetInt("port")
	dir, single := cmd.GetString("dir"), cmd.GetBool("single")
	if single {
		masters, chunks, disks, s3, nfs = 1, 1, 1, 1, 1
		if !cmd.HasFlag("dir") {
			dir = ".dev-single"
		}
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	key := filepath.Join(root, "cluster.key")
	if _, err := os.Stat(key); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(key, []byte(wire.NewClusterKey().String()+"\n"), 0600); err != nil {
			return err
		}
	}
	at := func(n int) string { return fmt.Sprintf("127.0.0.1:%d", port+n) }
	var list []string
	for i := range masters {
		list = append(list, fmt.Sprintf("m%d=%s", i+1, at(i*2)))
	}
	var nodes []*app.Config
	slot := 0
	add := func(name string, fill func(*app.Config)) {
		c := &app.Config{Name: name, ClusterKeyFile: key, Masters: list, Data: filepath.Join(root, name), Listen: at(slot * 2)}
		slot++
		fill(c)
		nodes = append(nodes, c)
	}
	if single {
		add("m1", func(c *app.Config) {
			c.Master = &app.MasterConfig{}
			c.Chunks = &app.ChunksConfig{Disks: []string{filepath.Join(root, "m1", "disk1")}}
			c.S3, c.NFS = &app.S3Config{Listen: at(90)}, &app.NFSConfig{Listen: at(95)}
			c.UI = &app.UIConfig{Listen: at(80), Password: "sennit"}
		})
		masters, chunks, s3, nfs = 0, 0, 0, 0
	}
	for i := range masters {
		add(fmt.Sprintf("m%d", i+1), func(c *app.Config) {
			c.Master = &app.MasterConfig{DownWait: app.Duration(30 * time.Second)}
			if i == 0 {
				c.UI = &app.UIConfig{Listen: at(80), Password: "sennit"}
			}
		})
	}
	for i := range chunks {
		add(fmt.Sprintf("c%d", i+1), func(c *app.Config) {
			c.Chunks = &app.ChunksConfig{}
			for d := range disks {
				c.Chunks.Disks = append(c.Chunks.Disks, filepath.Join(root, c.Name, fmt.Sprintf("disk%d", d+1)))
			}
		})
	}
	for i := range s3 {
		add(fmt.Sprintf("s3-%d", i+1), func(c *app.Config) { c.S3 = &app.S3Config{Listen: at(90 + i)} })
	}
	for i := range nfs {
		add(fmt.Sprintf("nfs-%d", i+1), func(c *app.Config) { c.NFS = &app.NFSConfig{Listen: at(95 + i)} })
	}

	self, err := os.Executable()
	if err != nil {
		return err
	}
	ended := make(chan string, len(nodes))
	var procs []*exec.Cmd
	defer func() {
		for _, p := range procs {
			p.Process.Signal(syscall.SIGTERM)
		}
		for range procs {
			select {
			case <-ended:
			case <-time.After(15 * time.Second):
				for _, p := range procs {
					p.Process.Kill()
				}
			}
		}
	}()
	for _, c := range nodes {
		var b bytes.Buffer
		if err := toml.NewEncoder(&b).Encode(c); err != nil {
			return err
		}
		path := filepath.Join(root, c.Name+".toml")
		if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
			return err
		}
		log, err := os.OpenFile(filepath.Join(root, c.Name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		p := exec.Command(self, "run", "--config", path)
		p.Env = app.WithoutSettings(os.Environ()) // one name or folder for all wouldn't do
		p.Stdout, p.Stderr = log, log
		p.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // ctrl-C is for this process, which stops them in order
		if err := p.Start(); err != nil {
			return err
		}
		log.Close()
		procs = append(procs, p)
		go func() { p.Wait(); ended <- c.Name }()
	}

	// A bucket and a user to begin with.
	conf := filepath.Join(root, "m1.toml")
	c, err := app.Load(conf)
	if err != nil {
		return err
	}
	remote, err := c.Remote()
	if err != nil {
		return err
	}
	cl := client.New(client.Config{Cluster: remote, Gateway: "dev", Kind: "cli", Patience: time.Minute})
	fmt.Println("starting", len(nodes), "processes...")
	ready := make(chan error, 1)
	user := filepath.Join(root, "s3-user")
	go func() {
		defer cl.Close()
		_, err := cl.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", WriteCopies: meta.DefaultWriteCopies, FileMode: 0644, DirMode: 0755})
		if meta.CodeOf(err) == meta.Exists {
			err = nil
		}
		if _, e := os.Stat(user); err == nil && errors.Is(e, os.ErrNotExist) {
			var u *meta.NewUser
			if u, err = cl.PutUser(ctx, meta.User{Name: "demo", Admin: true}, ""); err == nil {
				err = os.WriteFile(user, fmt.Appendf(nil, "export AWS_ACCESS_KEY_ID=%s\nexport AWS_SECRET_ACCESS_KEY=%s\n", u.User.Key, u.Secret), 0600)
			}
		}
		ready <- err
	}()
	for {
		select {
		case err := <-ready:
			if err != nil {
				return fmt.Errorf("the cluster didn't start, see %s/*.log: %w", root, err)
			}
			if single {
				s3, nfs = 1, 1
			}
			fmt.Printf("\nSennit is running. Ctrl-C stops it; the data stays in %s\n\n", root)
			fmt.Printf("  UI      http://%s  password: sennit\n", at(80))
			for i := range s3 {
				fmt.Printf("  S3      http://%s\n", at(90+i))
			}
			for i := range nfs {
				fmt.Printf("  NFS     %s\n", at(95+i))
			}
			fmt.Printf("\n  An S3 admin's keys are in  %s\n  Command line:  export SENNIT_CONFIG=%s\n\n", user, conf)
		case n := <-ended:
			ended <- n
			return fmt.Errorf("%s ended, see %s", n, filepath.Join(root, n+".log"))
		case <-ctx.Done():
			fmt.Println("stopping")
			return nil
		}
	}
}
