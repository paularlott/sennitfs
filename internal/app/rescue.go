package app

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/paularlott/sennitfs/internal/master"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/wire"
)

// masterAddr is where the others reach this master: where the list of masters
// says, or as it advertises itself.
func (c *Config) masterAddr(peers []wire.Peer) (string, error) {
	if i := slices.IndexFunc(peers, func(p wire.Peer) bool { return p.ID == c.Name }); i >= 0 {
		return peers[i].Addr, nil
	}
	addr := or(c.Advertise, c.Listen)
	if h, _, _ := net.SplitHostPort(addr); h == "" || net.ParseIP(h).IsUnspecified() {
		return "", fmt.Errorf("master %s isn't in the list of masters, so the others need its address: set advertise", c.Name)
	}
	return addr, nil
}

// CanRescue says why this machine can't have a first master made from a copy.
func (c *Config) CanRescue() error {
	if c.Master == nil || c.Data == "" {
		return errors.New("this has to be the configuration of a master")
	}
	if err := c.mayRun(); err != nil {
		return err
	}
	if err := c.mayWrite(); err != nil {
		return err
	}
	dir := filepath.Join(c.Data, "master")
	if has, err := master.HasData(dir); err != nil {
		return err
	} else if has {
		return fmt.Errorf("there is data of a master in %s. Move it away, but don't delete it before all is well", dir)
	}
	return nil
}

// Rescue makes the data of a first master from a copy of the metadata.
func Rescue(c *Config, copy *os.File, log *slog.Logger) error {
	if err := c.CanRescue(); err != nil {
		return err
	}
	peers, err := c.Peers()
	if err != nil {
		return err
	}
	addr, err := c.masterAddr(peers)
	if err != nil {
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
	key, err := c.Keys()
	if err != nil {
		return err
	}
	return master.Rescue(filepath.Join(c.Data, "master"), c.Name, addr, copy, key, log)
}

// mayWrite refuses to write a master's data as root where that is another user's,
// who couldn't read it then.
func (c *Config) mayWrite() error {
	i, err := os.Stat(c.Data)
	if err != nil {
		return nil // there is none yet
	}
	if s, ok := i.Sys().(*syscall.Stat_t); ok && int(s.Uid) != os.Geteuid() {
		who := fmt.Sprint("the user with id ", s.Uid)
		if u, err := user.LookupId(fmt.Sprint(s.Uid)); err == nil {
			who = u.Username
		}
		return fmt.Errorf("%s belongs to %s, so run this as %s, for example with sudo -u", c.Data, who, who)
	}
	return nil
}

// Promote prepares making this master, whose process was stopped, the only one.
// Nothing else can use its data until done is called.
func Promote(c *Config, log *slog.Logger) (p *master.Promotion, done func(), err error) {
	if c.Master == nil || c.Data == "" {
		return nil, nil, errors.New("this has to be the configuration of a master")
	}
	if err := errors.Join(c.mayRun(), c.mayWrite()); err != nil {
		return nil, nil, err
	}
	peers, err := c.Peers()
	if err != nil {
		return nil, nil, err
	}
	addr, err := c.masterAddr(peers)
	if err != nil {
		return nil, nil, err
	}
	if _, err := os.Stat(c.Data); err != nil {
		return nil, nil, err
	}
	unlock, err := lock(filepath.Join(c.Data, "lock"))
	if err != nil {
		return nil, nil, fmt.Errorf("%w. Stop SennitFS on this machine first", err)
	}
	if err = version.Keep(c.Data); err == nil {
		p, err = master.Promote(filepath.Join(c.Data, "master"), c.Name, addr, log)
	}
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return p, func() { p.Drop(); unlock() }, nil
}
