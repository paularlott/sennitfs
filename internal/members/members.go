// Package members is who is around, by gossip, and which master its leader
// election names. Both are advice: see docs/design.md.
package members

import (
	"crypto/sha256"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/codec/shamaton"
	"github.com/paularlott/gossip/encryption/aes"
	"github.com/paularlott/gossip/leader"
	"github.com/paularlott/logger"

	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/version"
	"github.com/paularlott/sennit/internal/wire"
)

type Config struct {
	Name      string // of this process, unique in the cluster
	Roles     []string
	Addr      string // for requests, shown to people
	Listen    string
	Advertise string
	Join      []string
	Key       wire.ClusterKey
	Logger    *slog.Logger
	// Masters is how many are configured, when this is one of them.
	Masters int
}

type Members struct {
	cluster *gossip.Cluster
	leader  *leader.LeaderElection
}

const (
	mName, mRoles, mAddr, mStand = "name", "roles", "addr", "stand"
)

func Start(c Config) (*Members, error) {
	gc := gossip.DefaultConfig()
	id := sha256.Sum256([]byte("sennit node " + c.Name))
	gc.NodeID = uuid.Must(uuid.FromBytes(id[:16])).String()
	gc.BindAddr, gc.AdvertiseAddr = c.Listen, c.Advertise
	gc.EncryptionKey, gc.Cipher = c.Key.Derive("gossip"), aes.New()
	gc.ApplicationVersion, gc.ApplicationVersionCheck = version.Version, version.Works
	gc.MsgCodec = shamaton.New()
	gc.Logger = logAdapter{c.Logger.With("part", "gossip")}
	gc.Transport = gossip.NewSocketTransport(gc)
	cl, err := gossip.NewCluster(gc)
	if err != nil {
		return nil, err
	}
	cl.LocalMetadata().SetString(mName, c.Name).SetString(mRoles, strings.Join(c.Roles, ",")).SetString(mAddr, c.Addr).SetString(mStand, "no")
	m := &Members{cluster: cl}
	if c.Masters > 0 {
		lc := leader.DefaultConfig()
		// Masters that may lead, and vote, are those that say so: one that is
		// recovering or can't reach a majority doesn't.
		lc.MetadataCriteria = map[string]string{mStand: "yes"}
		lc.MinClusterSize = c.Masters/2 + 1
		lc.ExpectedClusterSize = c.Masters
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
	return m, nil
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
			Addr: n.Metadata.GetString(mAddr), State: n.GetObservedState().String()})
	}
	slices.SortFunc(out, func(a, b meta.MemberStatus) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func (m *Members) Stop() {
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
