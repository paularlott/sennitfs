// Package members is who is around, by gossip, and which master its leader
// election names. Both are advice: see docs/design.md.
package members

import (
	"crypto/sha256"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/codec/shamaton"
	"github.com/paularlott/gossip/encryption/aes"
	"github.com/paularlott/gossip/leader"
	"github.com/paularlott/logger"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/wire"
)

type Config struct {
	Name      string // of this process, unique in the cluster
	Roles     []string
	Addr      string // for requests, shown to people
	Listen    string
	Advertise string
	Join      []string
	Keys      wire.Ring
	Logger    *slog.Logger
	// Master says whether this process has a master.
	Master bool
}

type Members struct {
	cluster *gossip.Cluster
	leader  *leader.LeaderElection
	keys    wire.Ring
	stop    chan struct{}
}

const (
	mName, mRoles, mAddr, mStand, mKeys = "name", "roles", "addr", "stand", "keys"
)

func Start(c Config) (*Members, error) {
	gc := gossip.DefaultConfig()
	gc.NodeID = nodeID(c.Name).String()
	gc.BindAddr, gc.AdvertiseAddr = c.Listen, c.Advertise
	gc.EncryptionKey, gc.Cipher = c.Keys.Old().Derive("gossip"), aes.New()
	for _, k := range c.Keys[:len(c.Keys)-1] {
		gc.PreviousEncryptionKeys = append(gc.PreviousEncryptionKeys, k.Derive("gossip"))
	}
	gc.ApplicationVersion, gc.ApplicationVersionCheck = version.Version, version.Works
	gc.MsgCodec = shamaton.New()
	gc.Logger = logAdapter{c.Logger.With("part", "gossip")}
	gc.Transport = gossip.NewSocketTransport(gc)
	cl, err := gossip.NewCluster(gc)
	if err != nil {
		return nil, err
	}
	cl.LocalMetadata().SetString(mName, c.Name).SetString(mRoles, strings.Join(c.Roles, ",")).SetString(mAddr, c.Addr).SetString(mStand, "no").SetString(mKeys, strings.Join(c.Keys.IDs(), ","))
	m := &Members{cluster: cl, keys: c.Keys, stop: make(chan struct{})}
	if c.Master {
		lc := leader.DefaultConfig()
		// Masters that may lead, and vote, are those that say so: one that is
		// recovering or can't reach a majority doesn't.
		lc.MetadataCriteria = map[string]string{mStand: "yes"}
		// How many there are is said by Size. Until then none is chosen.
		lc.MinClusterSize, lc.ExpectedClusterSize = 1000, 1000
		m.leader = leader.NewLeaderElection(cl, lc)
	}
	cl.Start()
	if m.leader != nil {
		m.leader.Start()
	}
	join := slices.DeleteFunc(slices.Clone(c.Join), func(a string) bool { return a == c.Advertise })
	if len(join) > 0 {
		if err := cl.Join(join); err != nil {
			c.Logger.Warn("joining the gossip cluster", "error", err)
		}
	}
	if len(c.Keys) > 1 {
		go m.changeKey(join, c.Logger)
	}
	return m, nil
}

// changeKey has gossip encrypted with the new cluster key once all that are around
// have it, and with the old one again if somebody comes who doesn't. With nobody
// around it tries one after the other, as the others may have only one of them.
func (m *Members) changeKey(join []string, log *slog.Logger) {
	keys := [2][]byte{m.keys[0].Derive("gossip"), m.keys[1].Derive("gossip")}
	id, now := m.keys[0].ID(), 1
	use := func(n int) {
		if n == now {
			return
		}
		if err := m.cluster.SetEncryptionKeys(keys[n], keys[1-n]); err != nil {
			log.Warn("changing the key of gossip", "error", err)
			return
		}
		now = n
		log.Info("gossip is encrypted with another key now", "key", m.keys[n].ID())
	}
	alone := 0
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-m.stop:
			return
		}
		others, without := 0, 0
		self := m.cluster.LocalNode().ID
		for _, n := range m.cluster.AliveNodes() {
			if n.ID != self {
				others++
				if !slices.Contains(strings.Split(n.Metadata.GetString(mKeys), ","), id) {
					without++
				}
			}
		}
		switch {
		case others > 0 && without == 0:
			alone = 0
			use(0)
		case others > 0:
			alone = 0
			use(1)
		case len(join) > 0:
			if alone++; alone%5 == 0 {
				use(1 - now)
				m.cluster.Join(join)
			}
		}
	}
}

// Size says how many masters there are.
func (m *Members) Size(n int) { m.leader.SetClusterSize(n, n/2+1) }

// Forget says that one isn't a master any more. If its process still runs, that
// says itself that it doesn't stand.
func (m *Members) Forget(name string) {
	id := gossip.NodeID(nodeID(name))
	for _, n := range m.cluster.AliveNodes() {
		if n.ID == id {
			return
		}
	}
	m.leader.ForgetNode(id)
}

func nodeID(name string) uuid.UUID {
	id := sha256.Sum256([]byte("sennit node " + name))
	return uuid.Must(uuid.FromBytes(id[:16]))
}

// Stand says whether this master may be chosen.
func (m *Members) Stand(yes bool) {
	v := "no"
	if yes {
		v = "yes"
	}
	if md := m.cluster.LocalMetadata(); md.GetString(mStand) != v {
		md.SetString(mStand, v)
	}
}

// Chosen says whether this master should be the active one.
func (m *Members) Chosen() bool { return m.leader.IsLeader() }

// Leader is the name of the chosen master, "" if none is known.
func (m *Members) Leader() string {
	if n := m.leader.GetLeader(); n != nil {
		return n.Metadata.GetString(mName)
	}
	return ""
}

// OnChange calls fn when this master is chosen or no longer is.
func (m *Members) OnChange(fn func()) { m.leader.WatchLeadership(func(bool, uint64) { fn() }) }

func (m *Members) List() (out []meta.MemberStatus) {
	for _, n := range m.cluster.Nodes() {
		out = append(out, meta.MemberStatus{ID: n.Metadata.GetString(mName), Role: n.Metadata.GetString(mRoles),
			Addr: n.Metadata.GetString(mAddr), State: n.GetObservedState().String(),
			InGossip: true, Keys: strings.Split(n.Metadata.GetString(mKeys), ",")})
	}
	slices.SortFunc(out, func(a, b meta.MemberStatus) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func (m *Members) Stop() {
	close(m.stop)
	if m.leader != nil {
		m.leader.Stop()
	}
	m.cluster.Stop()
}

// logAdapter gives gossip a logger. What it calls information is only of
// interest when debugging.
type logAdapter struct{ l *slog.Logger }

func (a logAdapter) Trace(string, ...any)               {}
func (a logAdapter) Debug(string, ...any)               {}
func (a logAdapter) Info(m string, kv ...any)           { a.l.Debug(m, kv...) }
func (a logAdapter) Warn(m string, kv ...any)           { a.l.Debug(m, kv...) }
func (a logAdapter) Error(m string, kv ...any)          { a.l.Warn(m, kv...) }
func (a logAdapter) Fatal(m string, kv ...any)          { a.l.Error(m, kv...); os.Exit(1) }
func (a logAdapter) With(k string, v any) logger.Logger { return logAdapter{a.l.With(k, v)} }
func (a logAdapter) WithError(err error) logger.Logger  { return logAdapter{a.l.With("error", err)} }
func (a logAdapter) WithGroup(g string) logger.Logger   { return logAdapter{a.l.WithGroup(g)} }
