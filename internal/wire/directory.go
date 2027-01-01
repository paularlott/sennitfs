package wire

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// MasterList is who the masters are, as a master tells it. /master/masters
type MasterList struct {
	Cluster string // see mlog.Set
	// Epoch and Index are where in the log it was changed last.
	Epoch, Index uint64
	Masters      []Peer
	// Second has the addresses on the storage network, by those in Masters, as far
	// as the master that is asked knows them.
	Second map[string]string `json:"-" msgpack:",omitempty"`
}

func (l *MasterList) newer(than *MasterList) bool {
	return l.Epoch > than.Epoch || l.Epoch == than.Epoch && l.Index > than.Index
}

// Directory is what a process knows of who the masters are. It begins with those
// that are configured, or that it was told of last time, and asks them.
type Directory struct {
	caller     *Caller
	configured []Peer
	path       string // where it is remembered, "" for nowhere
	log        *slog.Logger

	mu     sync.Mutex
	list   MasterList
	of     *Caller // for requests to masters, with the cluster
	odd    string  // the other cluster that was warned of last
	asked  time.Time
	asking chan struct{} // closed when that is over
}

func NewDirectory(c *Caller, configured []Peer, path string, log *slog.Logger) (*Directory, error) {
	d := &Directory{caller: c, of: c, configured: configured, path: path, log: log, list: MasterList{Masters: configured}}
	if path == "" {
		return d, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	var l MasterList
	if err == nil {
		err = json.Unmarshal(b, &l)
	}
	if err != nil || len(l.Masters) == 0 {
		log.Warn("who the masters are can't be read, going by the configuration", "file", path, "error", err)
		return d, nil
	}
	d.list, d.of = l, c.With(headerCluster, l.Cluster)
	return d, nil
}

// Masters returns those there are, and what to ask them with.
func (d *Directory) Masters() ([]Peer, *Caller) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.list.Masters, d.of
}

// Told takes in what a master says, if it is newer.
func (d *Directory) Told(l *MasterList) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if l.Cluster == "" || len(l.Masters) == 0 {
		return // nothing is certain yet
	}
	rescued := mlog.Replaces(l.Cluster, d.list.Cluster)
	if d.list.Cluster != "" && d.list.Cluster != l.Cluster && !rescued {
		if mlog.Replaces(d.list.Cluster, l.Cluster) {
			return // from before a rescue
		}
		if d.odd != l.Cluster {
			d.odd = l.Cluster
			d.log.Error("a master is of another cluster than this process has been in. If that is right, as after a second rescue, stop this process, delete the file and start it again", "cluster", l.Cluster, "masters", l.Masters, "file", d.path)
		}
		return
	}
	if d.list.Cluster != "" && !rescued && !l.newer(&d.list) {
		return
	}
	if !slices.Equal(d.list.Masters, l.Masters) {
		d.log.Info("the masters are", "masters", l.Masters)
	}
	d.list, d.of = *l, d.caller.With(headerCluster, l.Cluster)
	if d.path == "" {
		return
	}
	b, err := json.Marshal(l)
	if err == nil {
		if err = os.WriteFile(d.path+".new", b, 0600); err == nil {
			err = os.Rename(d.path+".new", d.path)
		}
	}
	if err != nil {
		d.log.Warn("remembering who the masters are", "error", err)
	}
}

// Refresh asks all that are known, and those configured, who the masters are.
// Many at once ask only once, and not more than once a second.
func (d *Directory) Refresh(ctx context.Context) {
	d.mu.Lock()
	if c := d.asking; c != nil {
		d.mu.Unlock()
		select {
		case <-c:
		case <-ctx.Done():
		}
		return
	}
	if time.Since(d.asked) < time.Second {
		d.mu.Unlock()
		return
	}
	done := make(chan struct{})
	d.asking = done
	ask := slices.Clone(d.list.Masters)
	for _, p := range d.configured {
		if !slices.ContainsFunc(ask, func(o Peer) bool { return o.Addr == p.Addr }) {
			ask = append(ask, p)
		}
	}
	d.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for _, p := range ask {
			wg.Go(func() {
				var l MasterList
				if d.caller.Call(ctx, p.Addr, "/master/masters", struct{}{}, &l) == nil {
					if r := d.caller.pool.routes; r != nil {
						for addr, second := range l.Second {
							r.Set(addr, second)
						}
					}
					d.Told(&l)
				}
			})
		}
		wg.Wait()
		d.mu.Lock()
		d.asked, d.asking = time.Now(), nil
		d.mu.Unlock()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
