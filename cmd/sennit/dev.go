package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

var devCommand = &cli.Command{
	Name:  "dev",
	Usage: "Start a whole cluster on this machine, to try SennitFS",
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "dir", DefaultValue: ".dev", Usage: "folder for its data, logs and configuration"},
		&cli.BoolFlag{Name: "single", Usage: "run one process with one of each part, and ignore the numbers below. The default folder is then .dev-single"},
		&cli.IntFlag{Name: "masters", DefaultValue: 3, Usage: "number of masters"},
		&cli.IntFlag{Name: "chunks", DefaultValue: 4, Usage: "number of chunk servers"},
		&cli.IntFlag{Name: "disks", DefaultValue: 2, Usage: "disks per chunk server (each is a folder)"},
		&cli.IntFlag{Name: "s3", DefaultValue: 2, Usage: "number of S3 servers"},
		&cli.IntFlag{Name: "nfs", DefaultValue: 2, Usage: "number of NFS servers"},
		&cli.IntFlag{Name: "port", DefaultValue: 7700, Usage: "first port to use"},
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
	plain := false // only this machine can reach it, and a browser would warn
	at := func(n int) string { return fmt.Sprintf("127.0.0.1:%d", port+n) }
	var list []string
	for i := range masters {
		list = append(list, fmt.Sprintf("m%d=%s", i+1, at(i*2)))
	}
	var nodes []*app.Config
	slot := 0
	add := func(name string, fill func(*app.Config)) {
		c := &app.Config{Name: name, Masters: list, Data: filepath.Join(root, name), Listen: at(slot * 2)}
		slot++
		if fill(c); c.Master != nil {
			c.ClusterKeyFile = key
		} else {
			c.KeyFile = filepath.Join(root, name+".key")
		}
		nodes = append(nodes, c)
	}
	if single {
		add("m1", func(c *app.Config) {
			c.Master = &app.MasterConfig{}
			c.Chunks = &app.ChunksConfig{Disks: []string{filepath.Join(root, "m1", "disk1")}}
			c.S3, c.NFS = &app.S3Config{Listen: at(90)}, &app.NFSConfig{Listen: at(95)}
			c.UI = &app.UIConfig{Listen: at(80), Password: "sennitfs", TLS: &plain}
		})
		masters, chunks, s3, nfs = 0, 0, 0, 0
	}
	for i := range masters {
		add(fmt.Sprintf("m%d", i+1), func(c *app.Config) {
			c.Master = &app.MasterConfig{DownWait: app.Duration(30 * time.Second)}
			if i == 0 {
				c.UI = &app.UIConfig{Listen: at(80), Password: "sennitfs", TLS: &plain}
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
	save := func(c *app.Config) (path string, err error) {
		var b bytes.Buffer
		if err := toml.NewEncoder(&b).Encode(c); err != nil {
			return "", err
		}
		path = filepath.Join(root, c.Name+".toml")
		return path, os.WriteFile(path, b.Bytes(), 0600)
	}
	start := func(c *app.Config) error {
		path, err := save(c)
		if err != nil {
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
		return nil
	}
	fmt.Println("starting", len(nodes), "processes...")
	// The masters first: only they can make keys for the others.
	for _, c := range nodes {
		if c.Master != nil {
			if err := start(c); err != nil {
				return err
			}
		}
	}

	c, err := app.Load(filepath.Join(root, "m1.toml"))
	if err != nil {
		return err
	}
	remote, err := c.Remote()
	if err != nil {
		return err
	}
	cl := client.New(client.Config{Cluster: remote, Gateway: "dev", Kind: "cli", Patience: time.Minute})
	defer cl.Close()
	ready := make(chan error, 2)
	user := filepath.Join(root, "s3-user")
	go func() { ready <- devKeys(ctx, cl, root, nodes) }()
	all := false
	conf := filepath.Join(root, "admin.toml")
	for {
		select {
		case err := <-ready:
			if err != nil {
				return fmt.Errorf("the cluster didn't start, see %s/*.log: %w", root, err)
			}
			if single {
				chunks, s3, nfs = 1, 1, 1
			}
			if !all {
				all = true
				for _, n := range []string{"admin", "mount"} {
					if _, err := save(&app.Config{Name: n, Masters: list, KeyFile: filepath.Join(root, n+".key")}); err != nil {
						return err
					}
				}
				for _, c := range nodes {
					if c.Master == nil {
						if err := start(c); err != nil {
							return err
						}
					}
				}
				go func() {
					err := devReady(ctx, cl, chunks, nodes)
					if err == nil {
						err = devDemo(ctx, cl, user)
					}
					ready <- err
				}()
				continue
			}
			fmt.Printf("\nSennitFS is running. Ctrl-C stops it; the data stays in %s\n\n", root)
			fmt.Printf("  UI      http://%s  user: admin  password: sennitfs\n", at(80))
			for i := range s3 {
				fmt.Printf("  S3      http://%s\n", at(90+i))
			}
			for i := range nfs {
				fmt.Printf("  NFS     %s\n", at(95+i))
			}
			fmt.Printf("\n  The S3 admin's keys are in  %s\n  Command line:  export SENNIT_CONFIG=%s\n  To mount it:    sennit mount --config %s FOLDER\n\n", user, conf, filepath.Join(root, "mount.toml"))
		case n := <-ended:
			ended <- n
			return fmt.Errorf("%s ended, see %s", n, filepath.Join(root, n+".log"))
		case <-ctx.Done():
			fmt.Println("stopping")
			return nil
		}
	}
}

// devKeys makes a key for each part that has no master, and for the command line
// and mounts. Those from an earlier start are used again, unless the masters'
// data is new.
func devKeys(ctx context.Context, cl *client.Client, root string, nodes []*app.Config) error {
	var known []*meta.Key
	if err := cl.Query(ctx, "keys", &meta.QKeys{}, &known); err != nil {
		return err
	}
	want := map[string][]string{"admin": {string(wire.RoleAdmin)}, "mount": {string(wire.RoleMount)}}
	for _, c := range nodes {
		if c.Master != nil {
			continue
		}
		var roles []string
		for _, x := range []struct {
			role wire.Role
			on   bool
		}{{wire.RoleChunks, c.Chunks != nil}, {wire.RoleS3, c.S3 != nil}, {wire.RoleNFS, c.NFS != nil}, {wire.RoleUI, c.UI != nil}} {
			if x.on {
				roles = append(roles, string(x.role))
			}
		}
		want[c.Name] = roles
	}
	for name, roles := range want {
		file := filepath.Join(root, name+".key")
		had := slices.IndexFunc(known, func(k *meta.Key) bool { return k.Name == name })
		if b, err := os.ReadFile(file); err == nil && had >= 0 {
			if p, err := wire.ParsePartKey(b); err == nil && p.ID == known[had].ID {
				continue
			}
		}
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if had >= 0 { // and nobody has it any more
			if err := cl.Do(ctx, "key-revoke", &meta.RevokeKey{Name: name}, nil); err != nil {
				return err
			}
		}
		if err := writeKey(ctx, file, &meta.NewKey{Name: name, Roles: roles}, cl); err != nil {
			return err
		}
	}
	return nil
}

// devDemo makes a bucket and a user to begin with. How many copies the bucket gets
// depends on the chunk servers there are.
func devDemo(ctx context.Context, cl *client.Client, user string) error {
	_, err := cl.CreateBucket(ctx, &meta.CreateBucket{Name: "demo", WriteCopies: meta.DefaultWriteCopies, FileMode: 0644, DirMode: 0755})
	if err != nil && meta.CodeOf(err) != meta.Exists {
		return err
	}
	if _, err := os.Stat(user); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	u, err := cl.PutUser(ctx, meta.User{Name: "demo", Admin: true}, "")
	if err != nil {
		return err
	}
	return os.WriteFile(user, fmt.Appendf(nil, "export AWS_ACCESS_KEY_ID=%s\nexport AWS_SECRET_ACCESS_KEY=%s\n", u.User.Key, u.Secret), 0600)
}

// devReady waits until all parts can be used.
func devReady(ctx context.Context, cl *client.Client, chunks int, nodes []*app.Config) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		up := 0
		if s, err := cl.Status(ctx); err == nil {
			for _, x := range s.Servers {
				if x.Up {
					up++
				}
			}
		}
		for _, c := range nodes {
			var l []string
			if c.S3 != nil {
				l = append(l, c.S3.Listen)
			}
			if c.NFS != nil {
				l = append(l, c.NFS.Listen)
			}
			for _, a := range l {
				if x, err := net.DialTimeout("tcp", a, time.Second); err != nil {
					up = -1
				} else {
					x.Close()
				}
			}
		}
		if up >= chunks {
			return nil
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return errors.New("not all parts are ready")
		}
	}
}
