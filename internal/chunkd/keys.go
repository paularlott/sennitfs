package chunkd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

// known is what the masters said of the keys: which are good, and the one this
// server signs its receipts with. It is kept on disk, so that a chunk server that
// can't reach a master goes on with what it knew last. Without any, only holders
// of the cluster key are served.
type known struct {
	path string

	mu      sync.Mutex
	kept    keptKeys
	unsaved bool
	good    map[string]bool
	gone    map[string]bool // were good since this process started
	base    int64           // the log's time
	at      time.Time       // when it was that
	newer   chan struct{}   // closed when a master answered
	soon    chan struct{}   // asks for a hello now
}

type keptKeys struct {
	IDs        []string
	ReceiptKey []byte
}

func openKnown(dir string) (*known, error) {
	k := &known{path: filepath.Join(dir, "keys"), good: map[string]bool{}, gone: map[string]bool{}, newer: make(chan struct{}), soon: make(chan struct{}, 1)}
	b, err := os.ReadFile(k.path)
	if errors.Is(err, os.ErrNotExist) {
		return k, nil
	} else if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &k.kept); err != nil {
		return nil, errors.New(k.path + " is damaged. Without it the server learns the keys again from the masters")
	}
	for _, id := range k.kept.IDs {
		k.good[id] = true
	}
	return k, nil
}

func (k *known) sum() []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	return meta.SumKeys(k.kept.IDs)
}

// told takes in what a master answered to a hello that was sent at some time.
func (k *known) told(w *wire.Welcome, sent time.Time) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.base, k.at = w.Now, sent
	k.unsaved = k.unsaved || !bytes.Equal(w.ReceiptKey, k.kept.ReceiptKey)
	k.kept.ReceiptKey = w.ReceiptKey
	if w.Keys != nil {
		k.unsaved = true
		for id := range k.good {
			k.gone[id] = true
		}
		k.kept.IDs, k.good = w.Keys.IDs, map[string]bool{}
		for _, id := range w.Keys.IDs {
			k.good[id] = true
			delete(k.gone, id)
		}
	}
	close(k.newer) // also when it brought nothing: who waits then knows
	k.newer = make(chan struct{})
	if !k.unsaved {
		return nil
	}
	b, err := json.Marshal(&k.kept)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(k.path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Rename(k.path+".new", k.path); err == nil {
		k.unsaved = false
	}
	return err
}

// prove signs a receipt for what was just stored.
func (k *known) prove(r *meta.Receipt) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.kept.ReceiptKey == nil {
		return // no master has answered yet. The chunk will be stored once more
	}
	r.At = time.Now().UnixNano()
	if k.base != 0 {
		r.At = k.base + int64(time.Since(k.at))
	}
	r.Prove(k.kept.ReceiptKey)
}

// Admit says whether a key is good: see wire.Door. One that isn't known may have
// just been made, so the masters are asked before it is refused.
func (s *Server) Admit(who *wire.Identity) error {
	k := s.known
	no := &meta.Error{Code: meta.Denied, Text: "chunk server " + s.cfg.Name + " doesn't know the key " + who.Name + ", or it was revoked"}
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	// Twice, as the first answer may have been on its way already.
	for try := 0; ; try++ {
		k.mu.Lock()
		good, gone, newer := k.good[who.ID], k.gone[who.ID], k.newer
		k.mu.Unlock()
		if good {
			return nil
		}
		if gone || try == 2 {
			return no
		}
		select {
		case k.soon <- struct{}{}:
		default:
		}
		select {
		case <-newer:
		case <-ctx.Done():
			return no
		}
	}
}
