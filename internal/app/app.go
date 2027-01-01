package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkd"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/members"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/room"
	"github.com/paularlott/sennitfs/internal/ui"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/wire"
)

// Flags are choices for one start, not for the configuration.
type Flags struct {
	RecoverMaster bool // its data is from a copy and may be old
	TrustData     bool // take part although it is known to be old
	NewDisks      bool // a chunk server's disk was replaced by an empty one
}

// Remote returns the network side of a client, for the command line too.
func (c *Config) Remote() (*wire.Remote, error) {
	_, cl, err := c.part.TLS()
	if err != nil {
		return nil, err
	}
	peers, err := c.Peers()
	if err != nil {
		return nil, err
	}
	caller := wire.NewCaller(cl).Idle(time.Duration(c.IdleTime))
	dir, err := wire.NewDirectory(caller, peers, "", slog.New(slog.DiscardHandler))
	return wire.NewRemote(caller, dir), err
}

func or[T comparable](v, def T) T {
	var zero T
	if v == zero {
		return def
	}
	return v
}

// Run runs the configured roles until ctx ends.
func Run(ctx context.Context, c *Config, f Flags, log *slog.Logger) (err error) {
	log = log.With("node", c.Name)
	if c.Name == "" || c.Data == "" || c.Listen == "" {
		return errors.New("name, data and listen have to be set")
	}
	if err := c.mayRun(); err != nil {
		return err
	}
	if err := os.MkdirAll(c.Data, 0700); err != nil {
		return err
	}
	unlock, err := lock(filepath.Join(c.Data, "lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if err := version.Keep(c.Data); err != nil {
		return err
	}
	serverTLS, clientTLS, err := c.part.TLS()
	if err != nil {
		return err
	}
	peers, err := c.Peers()
	if err != nil {
		return err
	}
	caller := wire.NewCaller(clientTLS).Idle(time.Duration(c.IdleTime))
	// Masters and chunk servers reach each other over the storage network, if there
	// is one, with connections of their own.
	storage := or(c.StorageAdvertise, c.StorageListen)
	over := func() (*wire.Caller, *wire.Routes) {
		if storage == "" {
			return caller, nil
		}
		r := wire.NewRoutes(log)
		return wire.NewCaller(clientTLS).Idle(time.Duration(c.IdleTime)).Over(r), r
	}
	ofMaster, masterRoutes := over()
	ofChunks, chunkRoutes := over()
	asks := caller // who the masters are
	if c.Chunks != nil {
		asks = ofChunks
	} else if c.Master != nil {
		asks = ofMaster
	}
	dir, err := wire.NewDirectory(asks, peers, filepath.Join(c.Data, "masters.json"), log)
	if err != nil {
		return err
	}
	advertise := or(c.Advertise, c.Listen)
	gossip := or(c.Gossip, next(c.Listen))
	gossipAdv := c.GossipAdvertise
	if gossipAdv == "" {
		h, _, _ := net.SplitHostPort(advertise)
		_, p, _ := net.SplitHostPort(gossip)
		gossipAdv = net.JoinHostPort(h, p)
	}

	mux := http.NewServeMux()
	door := &wire.Door{Key: c.part}
	var roles []string
	var closers []func()
	defer func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}()

	mon, err := c.monitor(log, &closers)
	if err != nil {
		return err
	}
	defer mon.stopping()

	var ms *master.Master
	if mc := c.Master; mc != nil {
		roles = append(roles, "master")
		addr, err := c.masterAddr(peers)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(peers, func(p wire.Peer) bool { return p.ID == c.Name }) {
			log.Info("this master isn't in the configured list. If it isn't in the cluster yet, add it", "command", "sennit master add "+c.Name+"="+addr)
		}
		alerts, err := c.alerts()
		if err != nil {
			return err
		}
		mcfg := master.Config{Alerts: alerts, ID: c.Name, Addr: addr, Masters: peers, Directory: dir, Dir: filepath.Join(c.Data, "master"),
			FlushEvery: flushEvery(mc.FlushEvery), Cache: int64(mc.CacheMB) << 20, Keys: c.keys, Logger: log, Recover: f.RecoverMaster, TrustData: f.TrustData,
			Init: meta.Init{ChunkSize: uint32(or(mc.ChunkSize, 1<<20)), Timing: meta.Timing{
				Ticket: int64(or(mc.TicketTime, Duration(time.Hour))), Unused: int64(or(mc.UnusedTime, Duration(10*time.Minute))),
				Session: int64(or(mc.SessionTime, Duration(time.Minute))), Removed: int64(or(mc.RemovedTime, Duration(time.Hour))),
				Build: int64(or(mc.UnfinishedTime, Duration(24*time.Hour)))}},
			Timing: master.Timing{DownWait: time.Duration(mc.DownWait), DeleteWait: time.Duration(mc.DeleteWait),
				LeftoverWait: time.Duration(mc.LeftoverWait), ScanEvery: time.Duration(mc.ScanEvery), RescueWait: time.Duration(mc.RescueWait),
				RepairRate: int64(mc.RepairMBps) * 1e6, Repairs: mc.Repairs, LateCopies: mc.LateCopies,
				NoBalance: mc.NoBalance, BalancePercent: mc.BalancePercent, BalanceRate: int64(mc.BalanceMBps) * 1e6}}
		mcfg.Second = storage
		mcfg.Caller, mcfg.Routes = ofMaster, masterRoutes
		for said := false; ; said = true {
			// Ending would only have it started again and again, until whatever does
			// that gives up.
			ms, err = master.New(mcfg)
			if !errors.Is(err, mlog.ErrNoRoom) && !room.Lacks(err) {
				break
			}
			if !said {
				log.Error("the master can't start before there is room on its disk", "in", c.Data, "error", err)
			}
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				return nil
			}
		}
		if err != nil {
			return fmt.Errorf("master: %w", err)
		}
		closers = append(closers, ms.Close)
		ms.Register(mux)
		door.Masters = ms.Admit
	}
	var cs *chunkd.Server
	if cc := c.Chunks; cc != nil {
		roles = append(roles, "chunks")
		disks, limits, err := cc.disks()
		if err != nil {
			return err
		}
		cs, err = chunkd.New(chunkd.Config{Name: c.Name, Machine: or(cc.Machine, c.Name), Addr: advertise, Second: storage, Routes: chunkRoutes, State: filepath.Join(c.Data, "chunks"),
			Disks: disks, Limits: limits, FlushEvery: flushEvery(cc.FlushEvery), MinFree: uint64(cc.MinFreeMB) << 20, CacheBytes: int64(cc.CacheMB) << 20, SumsBytes: int64(cc.SumsMB) << 20, Remote: wire.NewRemote(ofChunks, dir), Logger: log,
			Scrub: int64(cc.ScrubMBps) * 1e6, ScrubEvery: time.Duration(cc.ScrubEvery), NewDisks: f.NewDisks})
		if err != nil {
			return fmt.Errorf("chunk server: %w", err)
		}
		closers = append(closers, cs.Close)
		cs.Register(mux)
		door.Chunks = cs.Admit
	}

	if c.StorageListen != "" {
		stop, err := whenThere(c.StorageListen, log, func(l net.Listener) func() {
			srv := wire.Serve(l, mux, serverTLS, door, log)
			return func() { srv.Close() }
		})
		if err != nil {
			return fmt.Errorf("storage_listen: %w", err)
		}
		closers = append(closers, stop)
	}
	l, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return err
	}
	srv := wire.Serve(l, mux, serverTLS, door, log)
	closers = append(closers, func() { srv.Close() })

	for _, r := range []struct {
		name string
		on   bool
	}{{"s3", c.S3 != nil}, {"nfs", c.NFS != nil}, {"ui", c.UI != nil}} {
		if r.on {
			roles = append(roles, r.name)
		}
	}
	// Gossip is encrypted with the cluster key. Of a part without it the masters
	// know by what it asks them.
	if c.keys != nil {
		join := c.Join
		if len(join) == 0 {
			known, _ := dir.Masters()
			for _, p := range append(known, peers...) {
				join = append(join, next(p.Addr))
			}
		}
		mc := members.Config{Name: c.Name, Roles: roles, Addr: advertise, Listen: gossip, Advertise: gossipAdv, Join: join, Keys: c.keys, Logger: log}
		mc.Master = ms != nil
		mem, err := members.Start(mc)
		if err != nil {
			return fmt.Errorf("gossip: %w", err)
		}
		closers = append(closers, mem.Stop)
		if ms != nil {
			ms.Start(mem)
		}
	}
	if cs != nil {
		cs.Start()
	}

	// gateway makes the client one role works with.
	gateway := func(kind string, lost func()) *client.Client {
		cc := client.Config{Cluster: wire.NewRemote(caller, dir), Gateway: c.Name + "/" + kind, Kind: kind, Logger: log, OnSessionLost: lost}
		if kind == "nfs" {
			cc.Remember, cc.RememberMin = int64(or(c.NFS.MetaCacheMaxMB, metaCacheMax))<<20, int64(or(c.NFS.MetaCacheMinMB, metaCacheMin))<<20
			cc.RememberAge = time.Duration(c.NFS.MetaCacheAge)
			cc.CacheBytes, cc.DiskCache = int64(c.NFS.ContentCacheMB)<<20, c.NFS.DiskCache
			cc.Plain, _ = Plain(c.NFS.Compression) // checked by Load
		}
		if kind == "s3" {
			cc.CacheBytes, cc.DiskCache = int64(c.S3.ContentCacheMB)<<20, c.S3.DiskCache
			cc.Plain, _ = Plain(c.S3.Compression)
		}
		cl := client.New(cc)
		if c.OwnKey() {
			go cl.Stay(ctx) // or the masters wouldn't know of one that isn't used
		}
		mon.client(kind, cl)
		closers = append(closers, func() { cl.Close() })
		return cl
	}
	serve := func(what, listen string, t *TLSConfig, h http.Handler) error {
		l, err := net.Listen("tcp", listen)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		conf, err := c.tls(t, listen)
		if err != nil {
			l.Close()
			return fmt.Errorf("%s: %w", what, err)
		}
		if conf != nil {
			l = tls.NewListener(l, conf)
		}
		s := &http.Server{Handler: mon.count(what, h), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
			ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug)}
		go s.Serve(l)
		closers = append(closers, func() {
			// What was begun may end, but for what takes long.
			c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if s.Shutdown(c) != nil {
				s.Close()
			}
		})
		log.Info(what+" is ready", "addr", l.Addr().String(), "https", conf != nil)
		return nil
	}
	if u := c.UI; u != nil {
		pw, err := c.secret(u.Password, u.PasswordFile)
		if err != nil {
			return err
		}
		if pw != "" && !meta.GoodPassword(pw) {
			return errors.New("[ui]: the password has to have at least 8 characters")
		}
		// Those who are logged in stay so when it starts again, and with the cluster
		// key at any other UI.
		session := c.part.Derive("ui")
		if c.keys != nil {
			session = c.keys[0].Derive("ui")
		}
		if err := serve("ui", u.Listen, u.https(), ui.New(gateway("ui", nil), ui.Options{Context: ctx, Logger: log, Name: u.User, Password: pw, SessionKey: session})); err != nil {
			return err
		}
	}
	if err := gateways(c, log, gateway, serve, &closers); err != nil {
		return err
	}
	if c.keys == nil {
		go c.KeepKey(ctx, wire.NewRemote(caller, dir), log)
		log = log.With("key", c.part.Name)
	}
	mon.running(roles, ms, cs, func() *wire.Remote { return wire.NewRemote(caller, dir) })
	log.Info("running", "roles", roles, "addr", advertise)
	<-ctx.Done()
	if ms != nil {
		// While all here still answers, so that nobody has to wait.
		ms.Leave()
	}
	return nil
}
