// Package app runs the roles one process is configured for.
package app

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/dustin/go-humanize"
	"github.com/paularlott/sennitfs/internal/client"

	"github.com/paularlott/sennitfs/internal/wire"
)

// Config is the file each process is started with. A role runs when its section
// is there.
//
// Every setting with a usage has a flag and an environment variable of its own:
// see settings.go. Secrets don't, as others can see a command line.
type Config struct {
	// Name of this process, unique in the cluster.
	Name string `toml:"name" usage:"name of this process, unique in the cluster"`
	// KeyFile is this part's own key, from "sennit key create". It is all that a
	// part without a master needs.
	KeyFile string `toml:"key_file,omitempty" usage:"file with the key of this process. Masters use the cluster key instead" path:"yes"`
	// ClusterKey is the root of all keys, from "sennit key cluster", or the file that has
	// it. Masters need it. Another part works with it too, and may then do
	// anything.
	ClusterKey     string `toml:"cluster_key,omitempty"`
	ClusterKeyFile string `toml:"cluster_key_file,omitempty" usage:"file with the cluster key, for masters. While the key is being changed, it has the new key with the old one below it" path:"yes"`
	// Masters lists masters as "name=host:port". Those of a new cluster begin it
	// with this list, which has to be the same for each. After that it is only
	// whom to ask: the cluster itself knows who its masters are.
	Masters []string `toml:"masters" usage:"masters to connect to, as name=host:port. For a new cluster these are its first masters, and the list must be the same on each of them"`
	// Data is the folder for the data of this process, except chunks.
	Data string `toml:"data" usage:"folder for the data of this process, except chunks" path:"yes"`

	// Listen is where the other parts reach this one, and Advertise the address
	// they use, when that differs.
	Listen    string `toml:"listen" usage:"address to listen on for the other parts of the cluster"`
	Advertise string `toml:"advertise,omitempty" usage:"address the other parts use to connect, if different" default:"same as --listen"`
	// StorageListen is an address on a network of their own for what masters and
	// chunk servers send each other.
	StorageListen    string `toml:"storage_listen,omitempty" usage:"address on a separate storage network, for masters and chunk servers. They use it between each other" default:"none, uses --listen"`
	StorageAdvertise string `toml:"storage_advertise,omitempty" usage:"address the other masters and chunk servers use for that, if different" default:"same as --storage-listen"`
	// Gossip is the same for gossip (UDP and TCP): the next port unless given.
	Gossip          string `toml:"gossip,omitempty" usage:"address to listen on for gossip" default:"one port after --listen"`
	GossipAdvertise string `toml:"gossip_advertise,omitempty" usage:"address the other parts use for gossip, if different"`
	// Join lists gossip addresses to start from: the masters' unless given.
	Join []string `toml:"join,omitempty" usage:"gossip addresses to connect to first" default:"the masters"`

	// IdleTime is how long connections to other parts are kept without use.
	IdleTime Duration `toml:"idle_time,omitempty" usage:"close connections to other parts after this long without use" default:"5m"`

	LogLevel string `toml:"log_level,omitempty" usage:"log level: debug, info, warn or error" default:"info"`

	Master *MasterConfig `toml:"master,omitempty"`
	Chunks *ChunksConfig `toml:"chunks,omitempty"`
	S3     *S3Config     `toml:"s3,omitempty"`
	NFS    *NFSConfig    `toml:"nfs,omitempty"`
	UI     *UIConfig     `toml:"ui,omitempty"`

	// These two are no roles.
	Metrics *MetricsConfig `toml:"metrics,omitempty"`
	Alerts  *AlertsConfig  `toml:"alerts,omitempty"`

	path string
	keys wire.Ring // nil without the cluster key
	part *wire.PartKey
	// savedKeys are the cluster keys that the key file is known to be good for.
	savedKeys string
}

type Duration time.Duration

// flushEvery is a second unless given.
func flushEvery(d *Duration) time.Duration {
	if d == nil {
		return time.Second
	}
	return time.Duration(*d)
}

func (d *Duration) UnmarshalText(b []byte) error {
	x, err := time.ParseDuration(string(b))
	*d = Duration(x)
	return err
}
func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

type MasterConfig struct {
	// FlushEvery is how often the disk is told to store what was written (1s).
	// "0s" is before each answer. In between, a change is in the memory of a
	// majority of the masters.
	FlushEvery *Duration `toml:"flush_every,omitempty" usage:"how often the log is flushed to disk, or 0s to flush before every reply" default:"1s"`
	CacheMB    int       `toml:"cache_mb,omitempty" usage:"MB of memory for the read cache" default:"256"`

	// ChunkSize is fixed when the cluster is made, by the first active master.
	ChunkSize int `toml:"chunk_size,omitempty" usage:"default chunk size in bytes. Can't be changed after the cluster is created" default:"1048576"`
	// The active master's count, so all should have the same.
	TicketTime     Duration `toml:"ticket_time,omitempty" usage:"how long an uploaded chunk can wait to be used in a file" default:"1h"`
	UnusedTime     Duration `toml:"unused_time,omitempty" usage:"how long to keep a chunk that is no longer used" default:"10m"`
	SessionTime    Duration `toml:"session_time,omitempty" usage:"release the locks of a gateway after this long without contact" default:"1m"`
	RemovedTime    Duration `toml:"removed_time,omitempty" usage:"how long a deleted file stays readable for programs that have it open" default:"1h"`
	UnfinishedTime Duration `toml:"unfinished_time,omitempty" usage:"how long to keep an unfinished upload" default:"24h"`

	DownWait     Duration `toml:"down_wait,omitempty" usage:"how long a chunk server must be down before its chunks are copied to others" default:"5m"`
	DeleteWait   Duration `toml:"delete_wait,omitempty" usage:"how long to wait before deleting a chunk from disk" default:"10m"`
	LeftoverWait Duration `toml:"leftover_wait,omitempty" usage:"how long to wait before deleting a chunk the masters don't know" default:"24h"`
	RescueWait   Duration `toml:"rescue_wait,omitempty" usage:"how long to wait before deleting a chunk the masters don't know, after the cluster was rescued from a backup" default:"720h"`
	ScanEvery    Duration `toml:"scan_every,omitempty" usage:"how often to check the copies of all chunks" default:"10m"`
	RepairMBps   int      `toml:"repair_mbps,omitempty" usage:"maximum MB per second for repair, for the whole cluster" default:"100"`
	Repairs      int      `toml:"repairs,omitempty" usage:"number of chunks to repair at the same time" default:"8"`
	LateCopies   int      `toml:"late_copies,omitempty" usage:"number of remaining copies to make at the same time, after a write is confirmed" default:"32"`
	// Evening out how full the disks are.
	NoBalance      bool `toml:"no_balance,omitempty" usage:"turn off automatic rebalancing. Draining still moves chunks"`
	BalancePercent int  `toml:"balance_percent,omitempty" usage:"rebalance when a disk is this many percentage points from the average" default:"5"`
	BalanceMBps    int  `toml:"balance_mbps,omitempty" usage:"maximum MB per second for rebalancing, for the whole cluster" default:"50"`
}

type ChunksConfig struct {
	// Disks are folders, each with the most to use of it if there is to be a
	// limit: "/mnt/ssd1=100GB".
	Disks []string `toml:"disks" usage:"folders to store chunks in, one for each disk. Add a size to limit how much is used: /mnt/ssd1=100GB" path:"yes"`
	// Machine this runs on: copies are kept on different ones (name).
	Machine string `toml:"machine,omitempty" usage:"name of the machine this runs on. Copies are kept on different machines" default:"--name"`
	// FlushEvery is as for masters.
	FlushEvery *Duration `toml:"flush_every,omitempty" usage:"how often chunks are flushed to disk, or 0s to flush before every reply" default:"1s"`
	MinFreeMB  int       `toml:"min_free_mb,omitempty" usage:"MB to keep free on each disk" default:"2% of it, from 256 to 1024, but at most a tenth of a small disk"`
	CacheMB    int       `toml:"cache_mb,omitempty" usage:"MB of memory per disk to cache the list of chunks" default:"128"`
	SumsMB     int       `toml:"sums_mb,omitempty" usage:"MB of memory per disk to cache checksums. 1 MB covers about 800 MB of randomly read data" default:"64"`
	ScrubMBps  int       `toml:"scrub_mbps,omitempty" usage:"maximum MB per second for checking stored chunks, -1 to turn this off" default:"20"`
	ScrubEvery Duration  `toml:"scrub_every,omitempty" usage:"how often to check all stored chunks" default:"168h"`
}

// disks returns the folders, and the most to use of each, 0 for no limit.
func (c *ChunksConfig) disks() (folders []string, limits []uint64, err error) {
	for _, d := range c.Disks {
		folder, size, ok := strings.Cut(d, "=")
		var n uint64
		if ok {
			if n, err = humanize.ParseBytes(size); err != nil {
				return nil, nil, fmt.Errorf("disk %q: what is after = has to be a size, like 100GB", d)
			} else if n < 1e9 {
				return nil, nil, fmt.Errorf("disk %q: 1GB is the least to use of a disk", d)
			}
		}
		folders, limits = append(folders, folder), append(limits, n)
	}
	return folders, limits, nil
}

// storage checks the addresses on the storage network.
func (c *Config) storage() error {
	if c.StorageListen == "" {
		if c.StorageAdvertise != "" {
			return errors.New("storage_advertise needs storage_listen")
		}
		return nil
	}
	if c.Master == nil && c.Chunks == nil {
		return errors.New("storage_listen is only for masters and chunk servers")
	}
	h := ""
	for _, a := range []string{c.StorageListen, or(c.StorageAdvertise, c.StorageListen)} {
		host, port, err := net.SplitHostPort(a)
		if err != nil {
			return fmt.Errorf("storage_listen and storage_advertise are host:port: %w", err)
		}
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return errors.New("storage_listen and storage_advertise need a port from 1 to 65535, like 10.1.0.1:7700")
		}
		h = host // that the others use
	}
	if ip, err := netip.ParseAddr(h); h == "" || err == nil && ip.IsUnspecified() {
		return errors.New("storage_listen is for all addresses: say which one others use with storage_advertise")
	}
	return nil
}

type S3Config struct {
	Listen   string   `toml:"listen" usage:"address to listen on for S3"`
	Region   string   `toml:"region,omitempty" usage:"S3 region"`
	TLS      bool     `toml:"tls,omitempty" usage:"use HTTPS with a generated certificate. Clients must trust https-authority.pem from the data folder, which is the same on all machines with the cluster key"`
	TLSNames []string `toml:"tls_names,omitempty" usage:"more host names and addresses to put in the generated certificate"`
	TLSCert  string   `toml:"tls_cert,omitempty" usage:"certificate file for S3" path:"yes"`
	TLSKey   string   `toml:"tls_key,omitempty" usage:"key file of that certificate" path:"yes"`
	// ContentCacheMB is the memory for files' content.
	ContentCacheMB int `toml:"content_cache_mb,omitempty" usage:"MB of file content to cache in memory" default:"128, or 32 with a disk cache"`
	// DiskCache is a folder on this machine that keeps more of it, and how much.
	DiskCache string `toml:"disk_cache,omitempty" usage:"folder on this machine to cache more file content in, with a maximum size: /var/cache/sennitfs=10GB. Other processes can share it" default:"none" path:"yes"`
	// Compression is "s2" or "off". What is stored can be read either way.
	Compression string `toml:"compression,omitempty" usage:"compress stored data where that saves space: s2 or off" default:"s2"`
}

// In MB, unless configured.
const metaCacheMin, metaCacheMax = 256, 512

type NFSConfig struct {
	Listen string `toml:"listen" usage:"address to listen on for NFS"`
	// Allow lists who may connect, as addresses or networks (this machine only).
	Allow []string `toml:"allow,omitempty" usage:"addresses or networks that are allowed to connect" default:"this machine"`
	// RootSquash treats a client's root as nobody.
	RootSquash bool `toml:"root_squash,omitempty" usage:"treat root on clients as nobody"`
	// V4Lease is how long an NFSv4 client may be silent (30s). Its locks are
	// free again after a third more than that.
	V4Lease Duration `toml:"v4_lease,omitempty" usage:"how often NFSv4 clients must renew their lease. If a client takes a third longer than this, its locks are released" default:"30s"`
	// Metadata of files and folders is kept in memory, never more than
	// MetaCacheMaxMB (512; negative for none). While it is more than
	// MetaCacheMinMB (256), what wasn't used for MetaCacheAge (30m) is dropped.
	MetaCacheMinMB int      `toml:"meta_cache_min_mb,omitempty" usage:"MB of metadata that always stays in the memory cache, even if it isn't used" default:"256"`
	MetaCacheMaxMB int      `toml:"meta_cache_max_mb,omitempty" usage:"maximum MB of metadata to cache in memory, -1 to turn this off" default:"512"`
	MetaCacheAge   Duration `toml:"meta_cache_age,omitempty" usage:"drop metadata above the minimum from memory when not used for this long" default:"30m"`
	// ContentCacheMB is the memory for files' content.
	ContentCacheMB int `toml:"content_cache_mb,omitempty" usage:"MB of file content to cache in memory" default:"128, or 32 with a disk cache"`
	// DiskCache is a folder on this machine that keeps more of it, and how much.
	DiskCache string `toml:"disk_cache,omitempty" usage:"folder on this machine to cache more file content in, with a maximum size: /var/cache/sennitfs=10GB. Other processes can share it" default:"none" path:"yes"`
	// Compression is "s2" or "off". What is stored can be read either way.
	Compression string `toml:"compression,omitempty" usage:"compress stored data where that saves space: s2 or off" default:"s2"`
}

type UIConfig struct {
	Listen       string   `toml:"listen" usage:"address to listen on for the web UI"`
	User         string   `toml:"user,omitempty" usage:"name of the first user, who has full access (default: admin)"`
	Password     string   `toml:"password,omitempty"`
	PasswordFile string   `toml:"password_file,omitempty" usage:"file with the password of the first user, at least 8 characters. The user is created at the first sign in, if no other user has full access yet. After that you can remove the file" path:"yes"`
	TLS          *bool    `toml:"tls,omitempty" usage:"use HTTPS, with a generated certificate unless tls_cert is set. Browsers warn about it until they trust https-authority.pem from the data folder, which is the same on all machines with the cluster key. false is for plain HTTP" default:"true"`
	TLSNames     []string `toml:"tls_names,omitempty" usage:"more host names and addresses to put in the generated certificate"`
	TLSCert      string   `toml:"tls_cert,omitempty" usage:"certificate file for the web UI, instead of the generated one" path:"yes"`
	TLSKey       string   `toml:"tls_key,omitempty" usage:"key file of that certificate" path:"yes"`
}

func (c *S3Config) cache() int {
	if c == nil {
		return 0
	}
	return c.ContentCacheMB
}

func (c *NFSConfig) cache() int {
	if c == nil {
		return 0
	}
	return c.ContentCacheMB
}

func (c *S3Config) diskCache() *string {
	if c == nil {
		return nil
	}
	return &c.DiskCache
}

func (c *NFSConfig) diskCache() *string {
	if c == nil {
		return nil
	}
	return &c.DiskCache
}

func (c *S3Config) compression() string {
	if c == nil {
		return ""
	}
	return c.Compression
}

func (c *NFSConfig) compression() string {
	if c == nil {
		return ""
	}
	return c.Compression
}

// Plain reads a setting for compression, and says whether there is to be none.
func Plain(v string) (bool, error) {
	switch v {
	case "", "s2":
		return false, nil
	case "off":
		return true, nil
	}
	return false, fmt.Errorf("compression is %q, but can only be s2 or off", v)
}

// Load reads a configuration and checks it.
func Load(path string) (*Config, error) {
	c, err := read(path)
	if err != nil {
		return nil, err
	}
	return c, c.check()
}

// Reach is a configuration for asking a cluster, with a key's file.
func Reach(masters []string, keyFile string) (*Config, error) {
	c := &Config{Masters: masters, KeyFile: keyFile}
	return c, c.check()
}

func read(path string) (*Config, error) {
	c := &Config{path: path}
	md, err := toml.DecodeFile(path, c)
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		return nil, err // which names it
	} else if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("%s: unknown setting %q", path, u[0].String())
	}
	return c, nil
}

// file makes a path in the configuration relative to it.
func (c *Config) file(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(filepath.Dir(c.path), p)
}

func (c *Config) secret(value, file string) (string, error) {
	if value != "" || file == "" {
		return value, nil
	}
	b, err := os.ReadFile(c.file(file))
	return strings.TrimSpace(string(b)), err
}

func (c *Config) check() error {
	if err := c.readKey(); err != nil {
		return err
	}
	if _, err := c.Peers(); err != nil {
		return err
	}
	for what, t := range map[string]*TLSConfig{"s3": c.S3.https(), "ui": c.UI.https(), "metrics": c.Metrics.https()} {
		if t != nil {
			if err := t.check(what); err != nil {
				return err
			}
		}
	}
	// A negative one would never flush.
	if c.Master != nil && flushEvery(c.Master.FlushEvery) < 0 || c.Chunks != nil && flushEvery(c.Chunks.FlushEvery) < 0 {
		return errors.New("flush_every can't be negative")
	}
	// What was uploaded and isn't used yet looks like a chunk that nothing knows.
	if m := c.Master; m != nil && or(m.LeftoverWait, Duration(24*time.Hour)) <= or(m.TicketTime, Duration(time.Hour)) {
		return errors.New("leftover_wait has to be longer than ticket_time")
	}
	if n := c.NFS; n != nil && n.V4Lease != 0 && n.V4Lease < Duration(5*time.Second) {
		return errors.New("v4_lease has to be at least 5s")
	}
	if n := c.NFS; n != nil && n.MetaCacheMaxMB >= 0 && or(n.MetaCacheMinMB, metaCacheMin) > or(n.MetaCacheMaxMB, metaCacheMax) {
		return errors.New("meta_cache_max_mb can't be less than meta_cache_min_mb")
	}
	for _, n := range []int{c.S3.cache(), c.NFS.cache()} {
		if n != 0 && n < 16 {
			return errors.New("content_cache_mb can't be less than 16")
		}
	}
	for _, x := range []*string{c.S3.diskCache(), c.NFS.diskCache()} {
		if x != nil && *x != "" {
			folder, _, err := client.ParseCache(*x)
			if err != nil {
				return err
			}
			*x = c.file(folder) + (*x)[len(folder):]
		}
	}
	for _, v := range []string{c.S3.compression(), c.NFS.compression()} {
		if _, err := Plain(v); err != nil {
			return err
		}
	}
	if err := c.checkMonitor(); err != nil {
		return err
	}
	c.Data = c.file(c.Data)
	if c.Chunks != nil {
		for i := range c.Chunks.Disks {
			c.Chunks.Disks[i] = c.file(c.Chunks.Disks[i])
		}
		if _, _, err := c.Chunks.disks(); err != nil {
			return err
		}
	}
	return c.storage()
}

// Peers returns the configured masters.
func (c *Config) Peers() (out []wire.Peer, err error) {
	for _, m := range c.Masters {
		id, addr, ok := strings.Cut(m, "=")
		if _, _, err := net.SplitHostPort(addr); !ok || id == "" || err != nil {
			return nil, fmt.Errorf("masters: %q isn't name=host:port", m)
		}
		out = append(out, wire.Peer{ID: id, Addr: addr})
	}
	if len(out) == 0 {
		return nil, errors.New("no masters are configured")
	}
	return out, nil
}

// readKey reads the cluster key or that of this part.
func (c *Config) readKey() error {
	own := c.ClusterKey != "" || c.ClusterKeyFile != ""
	switch {
	case own && c.KeyFile != "":
		return errors.New("key_file and cluster_key_file are both given. A master needs only the cluster key, another part only its own")
	case c.KeyFile != "":
		b, err := os.ReadFile(c.file(c.KeyFile))
		if err != nil {
			return err
		}
		if c.part, err = wire.ParsePartKey(b); err != nil {
			return fmt.Errorf("%s: %w", c.file(c.KeyFile), err)
		}
	case own:
		s, err := c.secret(c.ClusterKey, c.ClusterKeyFile)
		if err != nil {
			return err
		}
		if c.keys, err = wire.ParseRing(s); err != nil {
			return err
		}
		if c.part, err = c.keys.Part(); err != nil {
			return err
		}
	default:
		return errors.New("no key is given: set key_file, or for a master cluster_key_file")
	}
	return nil
}

// OwnKey says whether there is a key of this part's own, and not the cluster key.
func (c *Config) OwnKey() bool { return c.keys == nil }

// KeyPath is the file with the cluster key, "" if it isn't in one.
func (c *Config) KeyPath() string {
	if c.ClusterKeyFile == "" {
		return ""
	}
	return c.file(c.ClusterKeyFile)
}

// Keys returns the cluster key, and the one before if there still is one, if this
// configuration has them.
func (c *Config) Keys() (wire.Ring, error) {
	if c.keys == nil {
		return nil, errors.New("this needs the cluster key: the configuration has only the key " + c.part.Name)
	}
	return c.keys, nil
}

// mayRun says why the key isn't one for what this process is to run.
func (c *Config) mayRun() error {
	if c.keys != nil {
		return nil
	}
	if c.Master != nil {
		return errors.New("a master needs the cluster key, which it makes the other keys with: set cluster_key_file instead of key_file")
	}
	for _, x := range []struct {
		role wire.Role
		on   bool
	}{{wire.RoleChunks, c.Chunks != nil}, {wire.RoleS3, c.S3 != nil}, {wire.RoleNFS, c.NFS != nil}, {wire.RoleUI, c.UI != nil}} {
		if x.on && !c.part.Is(x.role) {
			return fmt.Errorf("the key %s is for %s, not for %s", c.part.Name, wire.JoinRoles(c.part.Roles), x.role)
		}
	}
	if c.Chunks != nil && c.part.Name != c.Name {
		return fmt.Errorf("the key is that of %s, and this is %s: a chunk server's key has to have its name", c.part.Name, c.Name)
	}
	return nil
}

// next is an address one port further.
func next(addr string) string {
	h, p, err := net.SplitHostPort(addr)
	n, err2 := strconv.Atoi(p)
	if err != nil || err2 != nil {
		return addr
	}
	return net.JoinHostPort(h, strconv.Itoa(n+1))
}

func prefixes(l []string) (out []netip.Prefix, err error) {
	for _, s := range l {
		if a, err := netip.ParseAddr(s); err == nil {
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("allow: %w", err)
		}
		out = append(out, p)
	}
	return out, nil
}
