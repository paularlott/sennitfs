package meta

import (
	"errors"
	"slices"
	"strings"

	"github.com/cockroachdb/pebble/v2"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// skip is how far numbers are moved on from a copy of the state, so that none is
// given again that was given after the copy: more than there can have been.
const (
	skip   = 1 << 32
	skipID = 1 << 24 // buckets have 32 bits for theirs
)

// Rescue makes a state that was restored from a copy the beginning of a cluster
// with one master, and returns the first hard state of that. now is the time, and
// made when the copy was.
//
// Nothing that was agreed with anybody after the copy is known here. So all that
// others may still hold from then has to mean nothing any more:
//
//   - The position, and with it each file's version, goes on where the old
//     masters can't have been. Else a gateway could take a changed file for one
//     it has in memory. The same goes for the epoch, and the numbers of files,
//     buckets and sessions.
//   - Sessions end, with their locks and answers, and uploads allowed before.
//   - No chunk server counts as compared with the records: copies may have been
//     moved or deleted since.
//   - What nothing used, or was condemned, may be used by files made since the
//     copy. It is forgotten, and so kept with all else that isn't known here.
func (s *State) Rescue(now, made int64, id, addr string) (at mlog.Position, hs mlog.HardState, err error) {
	s.use.RLock()
	defer s.use.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ahead.drop()
	s.ahead, s.recent = nil, recent{}
	s.addrs.Store(nil)
	if s.at.Index == 0 {
		return at, hs, errors.New("there is nothing in the copy")
	}
	b := s.db.NewIndexedBatch()
	defer b.Close()
	defer func() {
		if p := recover(); p != nil {
			se, ok := p.(storeError)
			if !ok {
				panic(p)
			}
			err = se.err
		}
	}()
	t := &tx{b: s.db, dirty: map[string][]byte{}}
	i, ok := load[Info](t, key(kInfo))
	if !ok {
		return at, hs, errors.New("the copy is of a cluster that wasn't set up")
	}
	i.Now = max(i.Now, now)
	i.Rescued, i.CopyAt = i.Now, made
	i.NextIno += skip
	i.NextID += skipID
	if i.NextID >= 1<<32 {
		return at, hs, errors.New("no numbers for buckets are left")
	}
	t.save(key(kInfo), i)
	for _, x := range all[Server](&View{t}, kServer) {
		x.Instance = ""
		t.save(key(kServer, []byte(x.ID)), x)
	}
	t.scan(key(kChunk), nil, true, func(k, v []byte) bool {
		var c Chunk
		if err := Decode(v, &c); err != nil {
			panic(storeError{err})
		}
		if !c.Used() {
			t.del(k)
		}
		return true
	})
	if err := t.flush(b); err != nil {
		return at, hs, err
	}
	for _, k := range []byte{kSession, kGateway, kAnswer, kLock, kSessLock, kCondemned, kLeaving} {
		if err := b.DeleteRange([]byte{k}, []byte{k + 1}, nil); err != nil {
			return at, hs, err
		}
	}
	_, set, err := s.set()
	if err != nil {
		return at, hs, err
	}
	if at, set, hs, err = mlog.Rescued(s.at, set, id, addr); err != nil {
		return at, hs, err
	}
	if err := b.Set(kSet, slices.Concat(be8(at.Epoch), be8(at.Index), set), nil); err != nil {
		return at, hs, err
	}
	if err := b.Set(kApplied, append(be8(at.Epoch), be8(at.Index)...), nil); err != nil {
		return at, hs, err
	}
	if err := s.db.Apply(b, pebble.NoSync); err != nil {
		return at, hs, err
	}
	s.at = at
	return at, hs, s.db.Flush()
}

// Damaged finds files with a chunk of which no copy is good. It returns the
// bucket and path of up to max of them, and how many there are in all.
func (v *View) Damaged(good func(Copy) bool, max int) (paths []string, files int) {
	lost := map[Hash]bool{}
	v.t.scan(key(kChunk), nil, true, func(k, val []byte) bool {
		var c Chunk
		if err := Decode(val, &c); err != nil {
			panic(storeError{err})
		}
		for _, x := range c.Copies {
			if good(x) {
				return true
			}
		}
		if c.Used() {
			lost[Hash(k[1:])] = true
		}
		return true
	})
	if len(lost) == 0 {
		return nil, 0
	}
	last := uint64(0) // a file is counted once
	v.t.scan(key(kPiece), nil, true, func(k, val []byte) bool {
		ino := be8u(k[1:])
		if ino == last {
			return true
		}
		p := decodePiece(be8u(k[9:]), val)
		if !(p.Size > 0 && lost[p.Hash]) && !slices.ContainsFunc(p.Layers, func(l Layer) bool { return lost[l.Hash] }) {
			return true
		}
		last = ino
		if i, ok := v.t.inode(ino); ok && (i.Unlinked == 0 || i.Unlinked == Kept) {
			if files++; len(paths) < max {
				paths = append(paths, v.pathOf(i))
			}
		}
		return true
	})
	return paths, files
}

// PathOf is the bucket and path of a file, as far as is known.
func (v *View) PathOf(ino uint64) string {
	if i, ok := v.t.inode(ino); ok {
		return v.pathOf(i)
	}
	return "?"
}

// pathOf is the bucket and path of a file.
func (v *View) pathOf(i *Inode) string {
	var names []string
	for i.Parent != 0 {
		names = append([]string{i.Name}, names...)
		up, ok := v.t.inode(i.Parent)
		if !ok {
			return strings.Join(append([]string{"?"}, names...), "/")
		}
		i = up
	}
	bucket := "?"
	if b, ok := v.t.bucketByID(i.Bucket); ok {
		bucket = b.Name
	}
	if i.Unlinked == Kept {
		return bucket + "/" + i.Name + " (an older version)"
	}
	return strings.Join(append([]string{bucket}, names...), "/")
}
