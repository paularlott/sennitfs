package master

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/paularlott/sennit/internal/mlog"
	"github.com/paularlott/sennit/internal/wire"
)

// This file is for data of 0.1.0, which noted its fixed list of masters in a
// file. With no such data left it can go, but for making members of peers.

// oldMasters returns the masters a cluster begins with: those configured, or
// for data of 0.1.0 the ones it had, in the order that gave them their numbers.
func oldMasters(dir string, configured []wire.Peer) (l []mlog.Member, err error) {
	for _, p := range configured {
		l = append(l, mlog.Member{ID: p.ID, Addr: p.Addr})
	}
	b, err := os.ReadFile(filepath.Join(dir, "masters"))
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	} else if err != nil {
		return nil, err
	}
	var old []mlog.Member
	for _, id := range strings.Fields(string(b)) {
		i := slices.IndexFunc(l, func(m mlog.Member) bool { return m.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("the data in %s is of 0.1.0 with a master %q, which isn't configured: start with the list as it was, and change the masters after that", dir, id)
		}
		old = append(old, l[i])
	}
	return old, nil
}

// upgraded removes the note, once the log has taken over what it said.
func upgraded(dir string) { os.Remove(filepath.Join(dir, "masters")) }
