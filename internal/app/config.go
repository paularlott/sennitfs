// Package app runs the roles one process is configured for.
package app

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/paularlott/sennit/internal/wire"
)

// Config is the file each process is started with. A role runs when its section
// is there.
type Config struct {
	// Name of this process, unique in the cluster.
	Name string `toml:"name"`
	// ClusterKey is the secret all parts share, from "sennit key", or the file
	// that has it.
	ClusterKey     string `toml:"cluster_key,omitempty"`
	ClusterKeyFile string `toml:"cluster_key_file,omitempty"`
	// Masters lists all masters as "name=host:port", the same on every machine
	// and in the same order.
	Masters []string `toml:"masters"`
	// Data is the folder for what this process keeps, except chunks.
	Data string `toml:"data"`

	// Listen is where the other parts reach this one, and Advertise the address
	// they use, when that differs.
	Listen    string `toml:"listen"`
	Advertise string `toml:"advertise,omitempty"`
	// Gossip is the same for gossip (UDP and TCP): the next port unless given.
	Gossip          string `toml:"gossip,omitempty"`
	GossipAdvertise string `toml:"gossip_advertise,omitempty"`
	// Join lists gossip addresses to start from: the masters' unless given.
	Join []string `toml:"join,omitempty"`

	LogLevel string `toml:"log_level,omitempty"` // debug, info, warn, error

	Master *MasterConfig `toml:"master,omitempty"`
	Chunks *ChunksConfig `toml:"chunks,omitempty"`
	S3     *S3Config     `toml:"s3,omitempty"`
	NFS    *NFSConfig    `toml:"nfs,omitempty"`
	UI     *UIConfig     `toml:"ui,omitempty"`

	path string
	key  wire.ClusterKey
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
	FlushEvery *Duration `toml:"flush_every,omitempty"`
	CacheMB    int       `toml:"cache_mb,omitempty"` // of what is read (256)

	// These are fixed when the cluster is made, by the first active master.
	ChunkSize      int      `toml:"chunk_size,omitempty"`      // 1048576
	TicketTime     Duration `toml:"ticket_time,omitempty"`     // 1h: to use uploaded chunks within
	UnusedTime     Duration `toml:"unused_time,omitempty"`     // 24h: an unused chunk is kept
	SessionTime    Duration `toml:"session_time,omitempty"`    // 1m
	RemovedTime    Duration `toml:"removed_time,omitempty"`    // 1h: a removed file can still be read by who has it open
	UnfinishedTime Duration `toml:"unfinished_time,omitempty"` // 24h: an upload left half done is kept

	DownWait     Duration `toml:"down_wait,omitempty"`     // 5m: before repairing for a missing chunk server
	DeleteWait   Duration `toml:"delete_wait,omitempty"`   // 1h
	LeftoverWait Duration `toml:"leftover_wait,omitempty"` // 24h
	ScanEvery    Duration `toml:"scan_every,omitempty"`    // 10m
	RepairMBps   int      `toml:"repair_mbps,omitempty"`   // 100, in megabytes a second for the whole cluster
	Repairs      int      `toml:"repairs,omitempty"`       // 8 at once
}

type ChunksConfig struct {
	Disks []string `toml:"disks"`
	// Machine this runs on: copies are kept on different ones (name).
	Machine string `toml:"machine,omitempty"`
	// FlushEvery is as for masters.
	FlushEvery *Duration `toml:"flush_every,omitempty"`
	MinFreeMB  int       `toml:"min_free_mb,omitempty"`
	ScrubMBps  int       `toml:"scrub_mbps,omitempty"` // 20, -1 for none
	ScrubEvery Duration  `toml:"scrub_every,omitempty"`
}

type S3Config struct {
	Listen  string `toml:"listen"`
	Region  string `toml:"region,omitempty"`
	TLSCert string `toml:"tls_cert,omitempty"`
	TLSKey  string `toml:"tls_key,omitempty"`
}

type NFSConfig struct {
	Listen string `toml:"listen"`
	// Allow lists who may connect, as addresses or networks (this machine only).
	Allow []string `toml:"allow,omitempty"`
	// RootSquash treats a client's root as nobody.
	RootSquash bool `toml:"root_squash,omitempty"`
	// Remember is how many files' and names' metadata to keep in memory
	// (500,000, of some 300 bytes each; negative for none).
	Remember int `toml:"remember,omitempty"`
}

type UIConfig struct {
	Listen       string `toml:"listen"`
	Password     string `toml:"password,omitempty"`
	PasswordFile string `toml:"password_file,omitempty"`
	TLSCert      string `toml:"tls_cert,omitempty"`
	TLSKey       string `toml:"tls_key,omitempty"`
}

// Load reads a configuration and checks it.
func Load(path string) (*Config, error) {
	c := &Config{path: path}
	md, err := toml.DecodeFile(path, c)
	if err != nil {
		return nil, err
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("%s: unknown setting %q", path, u[0].String())
	}
	return c, c.check()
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
	s, err := c.secret(c.ClusterKey, c.ClusterKeyFile)
	if err != nil {
		return err
	}
	if c.key, err = wire.ParseClusterKey(s); err != nil {
		return err
	}
	peers, err := c.Peers()
	if err != nil {
		return err
	}
	if c.Master != nil && !slices.ContainsFunc(peers, func(p wire.Peer) bool { return p.ID == c.Name }) {
		return fmt.Errorf("this process has a [master] section, but %q isn't in masters", c.Name)
	}
	c.Data = c.file(c.Data)
	if c.Chunks != nil {
		for i := range c.Chunks.Disks {
			c.Chunks.Disks[i] = c.file(c.Chunks.Disks[i])
		}
	}
	return nil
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

func (c *Config) Key() wire.ClusterKey { return c.key }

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
