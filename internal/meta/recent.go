package meta

import (
	"bytes"
	"fmt"
	"slices"
	"sync/atomic"
)

// recent has records that entries read or changed last, as they are in the
// state after the last entry that was applied. Most entries need the same few:
// the session, the bucket, the file, its folder. Finding one in Pebble takes
// longer than all else that is done with it.
//
// Only who may call Apply uses it. All changes of the state go through there,
// so nothing in it is ever out of date.
type recent struct {
	young, old map[string][]byte // nil value: there is none
	bytes      int               // in young
	servers    [][2][]byte       // all of them, nil if not read yet
}

// recentBytes is how much half of it may take, keys and values and what it
// takes to keep them.
const (
	recentBytes = 8 << 20
	recentEach  = 100
)

// CheckRecent has all that is found there compared with the state, for tests.
var CheckRecent bool

// keeps says whether records of a kind are kept: those that are few, or that
// are used again soon. Chunks are neither.
func keeps(kind byte) bool {
	switch kind {
	case kInfo, kBucket, kBucketID, kInode, kPiece, kSession, kGateway, kCount, kLike, kSnapDir:
		return true
	}
	return false
}

func (r *recent) get(k []byte) (v []byte, ok bool) {
	if v, ok = r.young[string(k)]; ok {
		return v, true
	}
	if v, ok = r.old[string(k)]; ok {
		r.put(string(k), v)
	}
	return v, ok
}

func (r *recent) put(k string, v []byte) {
	if r.bytes > recentBytes || r.young == nil {
		r.old, r.young, r.bytes = r.young, map[string][]byte{}, 0
	}
	if old, ok := r.young[k]; ok {
		r.bytes += len(v) - len(old)
	} else {
		r.bytes += len(k) + len(v) + recentEach
	}
	r.young[k] = v
}

// applied takes in what a batch changed, and says whether servers were.
func (r *recent) applied(changed map[string][]byte) (servers bool) {
	for k, v := range changed {
		if k[0] == kServer {
			r.servers, servers = nil, true
		}
		if keeps(k[0]) {
			r.put(k, v)
		}
	}
	return servers
}

// addresses are those of all chunk servers, by name, for whoever asks where a file
// is. They are found out when first asked for, and after each change of a server
// there is a new, empty one of these. So who gets this before reading the state
// can keep here what was read.
type addresses struct {
	m atomic.Pointer[map[string]string]
}

// addressesOf must stay as they are: others have them too.
func (t *tx) addressesOf() map[string]string {
	if t.addrs != nil {
		if m := t.addrs.m.Load(); m != nil {
			return *m
		}
	}
	m := map[string]string{}
	t.scan(key(kServer), nil, true, func(_, v []byte) bool {
		s := serverOf(v)
		m[s.ID] = s.Addr
		return true
	})
	if t.addrs != nil {
		t.addrs.m.Store(&m)
	}
	return m
}

// getRecent is what get finds in b: the state with the entries before this one
// in the same batch. asked says whether it is known.
func (t *tx) getRecent(k []byte) (v []byte, asked bool) {
	if t.recent == nil || !keeps(k[0]) {
		return nil, false
	}
	v, asked = t.before[string(k)]
	if !asked {
		v, asked = t.recent.get(k)
	}
	if asked && CheckRecent {
		is, c, err := t.b.Get(k)
		if there := err == nil; there != (v != nil) || !bytes.Equal(is, v) {
			panic(fmt.Sprintf("recent has %q for %q, the state %q, %v", v, k, is, err))
		}
		if err == nil {
			c.Close()
		}
	}
	// Who asks may change what they get.
	return slices.Clone(v), asked
}

// remember is for what was just read from b as getRecent didn't have it.
func (t *tx) remember(k, v []byte) {
	if t.recent != nil && keeps(k[0]) {
		t.recent.put(string(k), slices.Clone(v))
	}
}

// scanServers is scan of all servers. They are few, but each change that adds
// a chunk goes through them.
func (t *tx) scanServers(fn func(k, v []byte) bool) {
	l := t.recent.servers
	if CheckRecent && l != nil {
		n := 0
		t.scanStored(key(kServer), nil, true, func(k, v []byte) bool {
			if n >= len(l) || !bytes.Equal(l[n][0], k) || !bytes.Equal(l[n][1], v) {
				panic(fmt.Sprintf("recent has other servers than the state, from %q on", k))
			}
			n++
			return true
		})
		if n != len(l) {
			panic("recent has more servers than the state")
		}
	}
	if l == nil {
		l = [][2][]byte{}
		t.scanStored(key(kServer), nil, true, func(k, v []byte) bool {
			l = append(l, [2][]byte{k, v})
			return true
		})
		t.recent.servers = l
	}
	for _, x := range l {
		if !fn(slices.Clone(x[0]), slices.Clone(x[1])) {
			return
		}
	}
}

// serversChanged says whether an entry before this one in the batch changed any.
func (t *tx) serversChanged() bool {
	_, ok := t.before[string(kServer)]
	return ok
}

// changedBefore has the next entries of the batch know of what this one did.
func (t *tx) changedBefore(k string, v []byte) {
	if t.before == nil {
		return
	}
	if k[0] == kServer {
		t.before[string(kServer)] = nil // stands for all of them
	} else if keeps(k[0]) {
		t.before[k] = v
	}
}
