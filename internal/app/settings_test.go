package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/wire"
)

// load runs a command with these flags. The library takes them from os.Args.
func load(t *testing.T, file string, args ...string) (c *Config, err error) {
	t.Helper()
	was := os.Args
	defer func() { os.Args = was }()
	os.Args = append([]string{"test"}, args...)
	root := &cli.Command{Name: "test", Flags: RunFlags(), Run: func(_ context.Context, cmd *cli.Command) error {
		c, err = LoadFor(cmd, file)
		return nil
	}}
	if e := root.Execute(t.Context()); e != nil {
		return nil, e
	}
	return c, err
}

func write(t *testing.T, more string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "n.toml")
	s := "name = \"n\"\nmasters = [\"n=h:1\"]\nlisten = \"h:1\"\ndata = \"d\"\ncluster_key = \"" + wire.NewClusterKey().String() + "\"\n" + more
	if err := os.WriteFile(f, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

// Every setting has a flag, but for the secrets.
func TestSettingsComplete(t *testing.T) {
	names := map[string]bool{}
	for _, s := range settings {
		s.make() // panics for a type it doesn't know
		if names[s.flag()] {
			t.Error("twice:", s.flag())
		}
		names[s.flag()] = true
	}
	var none []string
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for f := range typ.Fields() {
			switch {
			case f.Tag.Get("toml") == "":
			case f.Type.Kind() == reflect.Pointer && f.Type.Elem().Kind() == reflect.Struct:
				walk(f.Type.Elem())
			case f.Tag.Get("usage") == "":
				none = append(none, f.Name)
			}
		}
	}
	walk(reflect.TypeFor[Config]())
	if got := strings.Join(none, " "); got != "ClusterKey Password Token SMTPPassword WebhookURL WebhookSecret" {
		t.Error("without a flag:", got)
	}
}

func TestSettingsOrder(t *testing.T) {
	f := write(t, "[master]\nflush_every = \"2s\"\n[chunks]\ndisks = [\"a\"]\n")
	flush := func(want time.Duration, args ...string) {
		t.Helper()
		c, err := load(t, f, args...)
		if err != nil {
			t.Fatal(err)
		}
		if got := flushEvery(c.Master.FlushEvery); got != want {
			t.Errorf("%v: %v, not %v", args, got, want)
		}
		if got := flushEvery(c.Chunks.FlushEvery); got != time.Second {
			t.Errorf("the chunks' changed too: %v", got)
		}
	}
	flush(2 * time.Second)
	t.Setenv("SENNIT_MASTER_FLUSH_EVERY", "3s")
	flush(3 * time.Second)
	flush(0, "--master-flush-every", "0s")
}

func TestSettingsKinds(t *testing.T) {
	f := write(t, "[chunks]\ndisks = [\"a\"]\n[nfs]\nlisten = \"h:2\"\nroot_squash = true\n")
	here, _ := os.Getwd()
	c, err := load(t, f)
	if err != nil || c.Chunks.Disks[0] != filepath.Join(filepath.Dir(f), "a") || c.Data != filepath.Join(filepath.Dir(f), "d") {
		t.Fatal("relative to the file:", c, err)
	}
	t.Setenv("SENNIT_CHUNKS_DISKS", "x, /y")
	t.Setenv("SENNIT_DATA", "") // as good as not there
	c, err = load(t, f, "--nfs-root-squash=false", "--nfs-meta-cache-max-mb=-1", "--nfs-allow", "10.0.0.1", "--nfs-allow", "10.0.0.2", "--chunks-scrub-every", "2h")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Chunks.Disks, []string{filepath.Join(here, "x"), "/y"}) || c.Data != filepath.Join(filepath.Dir(f), "d") {
		t.Error(c.Chunks.Disks, c.Data)
	}
	if c.NFS.RootSquash || c.NFS.MetaCacheMaxMB != -1 || len(c.NFS.Allow) != 2 || c.Chunks.ScrubEvery != Duration(2*time.Hour) {
		t.Errorf("%+v %+v", c.NFS, c.Chunks)
	}
}

// Settings don't turn on roles.
func TestSettingsOfOtherRoles(t *testing.T) {
	f := write(t, "")
	t.Setenv("SENNIT_MASTER_FLUSH_EVERY", "3s")
	if c, err := load(t, f); err != nil || c.Master != nil {
		t.Error("a master by the environment:", err)
	}
	if _, err := load(t, f, "--chunks-disks", "/x"); err == nil || !strings.Contains(err.Error(), "no [chunks] section") {
		t.Error(err)
	}
}

func TestSettingsRefused(t *testing.T) {
	f := write(t, "[master]\n")
	for _, a := range []string{"--master-flush-every=-1s", "--master-flush-every=3", "--cluster-key-file=/none/there"} {
		if _, err := load(t, f, a); err == nil {
			t.Error("taken:", a)
		}
	}
	for _, x := range []struct {
		listen, advertise string
		ok                bool
	}{
		{"10.1.0.1:7700", "", true}, {"10.1.0.1:7700", "stor1:7701", true}, {"0.0.0.0:7700", "10.1.0.1:7700", true}, {":7700", "10.1.0.1:7700", true},
		{"10.1.0.1:0", "", false}, {"10.1.0.1:", "", false}, {"10.1.0.1:70000", "", false}, {"10.1.0.1", "", false}, {"0.0.0.0:7700", "", false}, {":7700", "", false},
		{"10.1.0.1:0", "10.1.0.1:7700", false}, {"10.1.0.1:7700", "10.1.0.1:0", false}, {"10.1.0.1:7700", "0.0.0.0:7700", false}, {"", "10.1.0.1:7700", false},
	} {
		if _, err := load(t, f, "--storage-listen="+x.listen, "--storage-advertise="+x.advertise); (err == nil) != x.ok {
			t.Errorf("storage_listen %q and storage_advertise %q: %v", x.listen, x.advertise, err)
		}
	}
	f = write(t, "[s3]\nlisten = \":1\"\n")
	for v, ok := range map[string]bool{"s2": true, "off": true, "zip": false} {
		if _, err := load(t, f, "--s3-compression="+v); (err == nil) != ok {
			t.Errorf("compression %s: %v", v, err)
		}
	}
}

// A key file given goes before the key in the file, which stays as it is.
func TestSettingsKeyFile(t *testing.T) {
	f := write(t, "")
	key := wire.NewClusterKey()
	k := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(k, []byte(key.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if c, err := load(t, f, "--cluster-key-file", k); err != nil || len(c.keys) != 1 || c.keys[0] != key {
		t.Error("another key", err)
	}
	if _, err := load(t, "", "--masters", "n=h:1", "--cluster-key-file", k); err != nil {
		t.Error("without a file:", err)
	}
	// Nothing given: it is looked for.
	t.Chdir(t.TempDir())
	was := places
	defer func() { places = was }()
	places = []string{was[0], filepath.Join(t.TempDir(), "sennit.toml")}
	if _, err := load(t, ""); err == nil || !strings.Contains(err.Error(), "Give --config") {
		t.Error("nothing given, and taken", err)
	}
	named := func(p, name string) {
		t.Helper()
		s := "name = \"" + name + "\"\nmasters = [\"n=h:1\"]\nlisten = \"h:1\"\ndata = \"d\"\ncluster_key = \"" + key.String() + "\"\n"
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	named(places[1], "second")
	if c, err := load(t, ""); err != nil || c.Name != "second" {
		t.Error("the second place", c, err)
	}
	named(places[0], "first")
	if c, err := load(t, ""); err != nil || c.Name != "first" {
		t.Error("the first place", c, err)
	}
	if c, err := load(t, f); err != nil || c.Name != "n" {
		t.Error("the one that is named", c, err)
	}
	if c, err := load(t, "", "--masters", "n=h:1", "--cluster-key-file", k); err != nil || c.Name != "" {
		t.Error("with the masters given none is read", c, err)
	}
	// One that can't be read is said so, and not passed over.
	if err := os.WriteFile(places[0], []byte("name = "), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := load(t, ""); err == nil || !strings.Contains(err.Error(), places[0]) {
		t.Error("a broken one", err)
	}
	env := WithoutSettings([]string{"PATH=x", "SENNIT_NAME=a", "SENNIT_CONFIG=c", "SENNIT_MASTER_FLUSH_EVERY=3s"})
	if !reflect.DeepEqual(env, []string{"PATH=x", "SENNIT_CONFIG=c"}) {
		t.Error(env)
	}
}

// A part's own key is enough for all but a master, and only for what it is for.
func TestSettingsOwnKey(t *testing.T) {
	root := wire.NewClusterKey()
	dir := t.TempDir()
	file := func(name string, roles ...wire.Role) string {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		made, err := wire.Ring{root}.Sign(pub, name, roles)
		if err != nil {
			t.Fatal(err)
		}
		k, err := wire.NewPartKey(priv, &made)
		if err != nil {
			t.Fatal(err)
		}
		b, err := k.File()
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(dir, name+"-"+wire.JoinRoles(roles)+".key")
		if err := os.WriteFile(f, b, 0600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	all := filepath.Join(dir, "cluster.key")
	if err := os.WriteFile(all, []byte(root.String()), 0600); err != nil {
		t.Fatal(err)
	}
	chunks := file("n", wire.RoleChunks)
	for _, x := range []struct {
		more, key, want string
	}{
		{"[chunks]\ndisks = [\"a\"]\n", chunks, ""},
		{"[chunks]\ndisks = [\"a\"]\n", file("other", wire.RoleChunks), "has to have its name"},
		{"[chunks]\ndisks = [\"a\"]\n", file("n", wire.RoleS3), "not for chunks"},
		{"[chunks]\ndisks = [\"a\"]\n[s3]\nlisten = \":1\"\n", chunks, "not for s3"},
		{"[chunks]\ndisks = [\"a\"]\n[s3]\nlisten = \":1\"\n", file("n", wire.RoleChunks, wire.RoleS3), ""},
		{"[master]\n", file("n", wire.RoleAdmin), "a master needs the cluster key"},
	} {
		c, err := load(t, write(t, x.more), "--key-file", x.key) // and not the cluster key in the file
		if err != nil {
			t.Fatal(err)
		}
		if err := c.mayRun(); (err == nil) != (x.want == "") || err != nil && !strings.Contains(err.Error(), x.want) {
			t.Errorf("%q with %s: %v", x.more, filepath.Base(x.key), err)
		}
		if _, err := c.Keys(); err == nil || !c.OwnKey() {
			t.Error("it has the cluster key")
		}
	}
	f := write(t, "")
	if _, err := load(t, f, "--key-file", chunks, "--cluster-key-file", all); err == nil {
		t.Error("both kinds taken")
	}
	if _, err := load(t, f, "--key-file", all); err == nil || !strings.Contains(err.Error(), "cluster_key_file") {
		t.Error("a cluster key as a part's:", err)
	}
	t.Setenv("SENNIT_KEY_FILE", chunks)
	if c, err := load(t, f); err != nil || !c.OwnKey() {
		t.Error("from the environment:", err)
	}
	if c, err := load(t, f, "--cluster-key-file", all); err != nil || c.OwnKey() {
		t.Error("a flag goes before it:", err)
	}
}

func TestDiskLimits(t *testing.T) {
	f := write(t, "[chunks]\ndisks = [\"a=30GB\", \"/b=1.5TB\", \"/c\"]\n")
	c, err := load(t, f)
	if err != nil {
		t.Fatal(err)
	}
	disks, limits, err := c.Chunks.disks()
	if err != nil || !reflect.DeepEqual(disks, []string{filepath.Join(filepath.Dir(f), "a"), "/b", "/c"}) || !reflect.DeepEqual(limits, []uint64{30e9, 1.5e12, 0}) {
		t.Error(disks, limits, err)
	}
	c, err = load(t, f, "--chunks-disks", "/x=30GiB", "--chunks-disks", "/y=100GB")
	if err != nil {
		t.Fatal(err)
	}
	if disks, limits, _ = c.Chunks.disks(); !reflect.DeepEqual(disks, []string{"/x", "/y"}) || !reflect.DeepEqual(limits, []uint64{30 << 30, 100e9}) {
		t.Error(disks, limits)
	}
	for _, bad := range []string{"/x=", "/x=much", "/x=30", "/x=-1GB"} {
		if _, err := load(t, f, "--chunks-disks", bad); err == nil {
			t.Error("taken:", bad)
		}
	}
}
