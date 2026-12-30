package chunkd

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
)

// When a chunk was last read decides whether it is idle, and moves to other
// disks. Only those read within the time that matters are kept, in memory: some
// 40 bytes for each. They are saved now and then, so what a crash loses is
// little, and makes a chunk seem idle a bit early at worst.

const (
	readsSaved = 5 * time.Minute
	readsAgain = 10 * time.Second // reads of one chunk this close together count as one
	readsTold  = 5000             // at once
	readsMagic = "SENNITR1"
)

type reads struct {
	file string

	mu    sync.Mutex
	keep  time.Duration // 0: nothing is noted
	since int64         // Unix seconds
	last  map[uint64]uint32
	watch []string
	told  map[meta.Hash]time.Time // on disks in watch, and when
	tell  []meta.Hash
	dirty bool
}

func short(h meta.Hash) uint64 { return binary.BigEndian.Uint64(h[:]) }

func newReads(file string) *reads {
	r := &reads{file: file, last: map[uint64]uint32{}, told: map[meta.Hash]time.Time{}}
	r.load()
	return r
}

// step is how exact times are. The next is only written down after that long.
func (r *reads) step() int64 { return max(int64(r.keep/time.Second)/50, 1) }

func (r *reads) note(h meta.Hash, disk string) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keep == 0 {
		return
	}
	if k := short(h); int64(r.last[k]) <= now.Unix() {
		r.last[k], r.dirty = uint32(now.Unix()+r.step()), true
	}
	if slices.Contains(r.watch, disk) && len(r.tell) < readsTold && now.Sub(r.told[h]) >= readsAgain {
		if len(r.told) >= 10*readsTold {
			clear(r.told)
		}
		r.told[h] = now
		r.tell = append(r.tell, h)
	}
}

// telling takes what the master is to be told of.
func (r *reads) telling() []meta.Hash {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.tell
	r.tell = nil
	return l
}

// welcome sets what to note, as the master says.
func (r *reads) welcome(keep time.Duration, watch []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case keep == 0 && r.keep != 0:
		clear(r.last)
		r.since = 0
		os.Remove(r.file)
	case keep > 0 && (r.since == 0 || keep > r.keep && r.keep > 0):
		// What was read before the time kept until now is forgotten.
		since := time.Now()
		if r.since != 0 {
			since = since.Add(-r.keep)
		}
		r.since, r.dirty = max(since.Unix(), r.since), true
	}
	if r.keep, r.watch = keep, watch; len(watch) == 0 {
		clear(r.told)
		r.tell = nil
	}
}

// of says when the chunks of a list were read.
func (r *reads) of(l []chunkstore.Info) (at []int64, since int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keep == 0 {
		return nil, 0
	}
	at = make([]int64, len(l))
	for i, x := range l {
		at[i] = int64(r.last[short(x.Hash)])
	}
	return at, r.since
}

// save writes what is still of interest.
func (r *reads) save() error {
	r.mu.Lock()
	if !r.dirty || r.keep == 0 {
		r.mu.Unlock()
		return nil
	}
	r.dirty = false
	old := time.Now().Add(-r.keep).Unix()
	b := []byte(readsMagic)
	b = binary.BigEndian.AppendUint64(b, uint64(r.keep))
	b = binary.BigEndian.AppendUint64(b, uint64(r.since))
	for k, at := range r.last {
		if int64(at) < old {
			delete(r.last, k)
			continue
		}
		b = binary.BigEndian.AppendUint64(b, k)
		b = binary.BigEndian.AppendUint32(b, at)
	}
	r.mu.Unlock()
	if err := os.WriteFile(r.file+".new", b, 0600); err != nil {
		return err
	}
	return os.Rename(r.file+".new", r.file)
}

// load reads what was saved. Without it, nothing is idle until the time has
// passed anew.
func (r *reads) load() error {
	f, err := os.Open(r.file)
	if err != nil {
		return err
	}
	defer f.Close()
	in := bufio.NewReader(f)
	var head [24]byte
	if _, err := io.ReadFull(in, head[:]); err != nil || string(head[:8]) != readsMagic {
		return errors.New("not a list of reads")
	}
	last := map[uint64]uint32{}
	var x [12]byte
	for {
		if _, err := io.ReadFull(in, x[:]); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		last[binary.BigEndian.Uint64(x[:])] = binary.BigEndian.Uint32(x[8:])
	}
	r.keep, r.since, r.last = time.Duration(binary.BigEndian.Uint64(head[8:])), int64(binary.BigEndian.Uint64(head[16:])), last
	return nil
}

func (s *Server) savingReads() {
	for more := true; more; {
		more = s.sleep(readsSaved)
		if err := s.idle.save(); err != nil {
			s.log.Warn("saving when chunks were read", "error", err)
		}
	}
}

func readsFile(state string) string { return filepath.Join(state, "reads") }
