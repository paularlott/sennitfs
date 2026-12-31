package chunkstore

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/paularlott/sennitfs/internal/room"
)

type pack struct {
	id uint32
	f  *os.File

	mu   sync.RWMutex // held to read from f, and to close it
	gone bool

	// Under store.mu.
	size int64
	use  use
	// How many deletions it has, by the pack that has what was deleted. They
	// are needed as long as that is there.
	dels map[uint32]int64
}

// use is how much of a pack is still needed, but for deletions.
type use struct{ bytes, data, chunks int64 }

// needed is how many bytes of a pack are. mu is held.
func (s *store) needed(p *pack) int64 {
	n := p.use.bytes
	for id, k := range p.dels {
		if id != p.id && s.packs[id] != nil {
			n += k * (headSize + stampSize)
		}
	}
	return n
}

type place struct {
	pack uint32
	at   int64
}

func (p place) before(o place) bool { return p.pack < o.pack || p.pack == o.pack && p.at < o.at }

type store struct {
	dir  string
	id   string
	o    Options
	log  *slog.Logger
	lock *os.File
	db   *pebble.DB

	ops    chan *op
	quit   chan struct{}
	wg     sync.WaitGroup
	closeM sync.RWMutex // held for reading by calls in progress
	closed bool
	reclM  sync.Mutex // one reclaim at a time

	// Only the writer changes these, under mu.
	mu     sync.RWMutex
	packs  map[uint32]*pack
	cur    *pack
	total  use
	safe   place // everything before is on the disk
	broken error

	written int64 // since the system was last told to begin writing out

	spaceM  sync.Mutex
	slackM  sync.Mutex
	slackTo time.Time // until then slack is right enough
	slack   int64     // what compacting would give back
	spaceAt time.Time
	spaceT  uint64
	spaceF  uint64
	spaceI  uint64 // that the index takes

	files    *room.FS      // of the index
	reserve  *room.Reserve // nil for none
	reserved uint64        // its size
	noRoom   time.Time     // when that compacting lacks room was last said

	// writing and flushing are since when that goes on, Unix ns, 0 when it doesn't.
	writing, flushing atomic.Int64

	coming atomic.Int64 // bytes of chunks on their way to the writer

	sums *sums // for reading parts of chunks

	reads, writes atomic.Uint64
}

// op is something for the writer to do.
type op struct {
	kind   byte
	hash   Hash
	data   []byte
	packed bool // data is compressed
	stamp  Stamp
	fresh  bool  // the content that is there is no good
	from   place // of a chunk to be moved, or lost
	err    error
	done   chan struct{}
}

const (
	opPut  = 'p'
	opDel  = 'd'
	opMove = 'm' // to the current pack, if it still is at from
	opLose = 'l' // its content can't be read
	opGone = 'g' // the pack in from has nothing needed any more
	opRoll = 'r' // go on in a new pack
)

func Open(dir string, o Options) (Store, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.PackSize > 3<<30 {
		return nil, errors.New("chunkstore: packs can't be larger than 3 GiB")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := o.sizes(dir); err != nil {
		return nil, err
	}
	lock, err := lockDir(dir)
	if err != nil {
		return nil, err
	}
	s := &store{dir: dir, o: o, log: o.Logger, lock: lock, packs: map[uint32]*pack{},
		ops: make(chan *op, 256), quit: make(chan struct{}), sums: newSums(cmp.Or(o.SumsBytes, sumsKept))}
	if err := s.open(); err != nil {
		if s.db != nil {
			s.db.Close()
		}
		for _, p := range s.packs {
			p.f.Close()
		}
		lock.Close()
		return nil, err
	}
	s.wg.Go(s.writer)
	if o.FlushEvery > 0 {
		s.wg.Go(s.flusher)
	}
	return s, nil
}

// sizes works out what isn't given from how large the disk is.
func (o *Options) sizes(dir string) error {
	total, _, err := diskSpace(dir)
	if err != nil {
		return err
	}
	if o.MinFree == 0 {
		o.MinFree = min(1<<30, max(total/50, min(256<<20, total/10)))
	}
	if o.Slow == 0 {
		o.Slow = 10 * time.Second
	}
	if o.PackSize == 0 {
		// To compact a pack takes room for nearly all of it, and that has to come
		// from what is left free. But there shouldn't be thousands of them.
		o.PackSize = min(512<<20, max(int64(o.MinFree/2), int64(total/1000), 8<<20))
		if o.Limit > 0 {
			o.PackSize = min(o.PackSize, int64(o.Limit/10))
		}
	}
	return nil
}

func (s *store) packPath(id uint32) string {
	return filepath.Join(s.dir, packsName, fmt.Sprintf("%08x.pack", id))
}

func (s *store) open() (err error) {
	if s.id, err = diskID(s.dir); err != nil {
		return err
	}
	var start *room.Reserve
	if n := min(s.o.MinFree/8, 16<<20); n >= 1<<20 && s.o.MinFree < 1<<40 {
		s.reserve, s.reserved = room.NewReserve(s.dir, "reserve", int64(n)), n
		// Also when that was used up what is here has to be readable after a start.
		start = room.NewReserve(s.dir, "reserve-start", 2*openNeeds)
	}
	s.files = room.NewFS(cmp.Or(s.o.files, vfs.Default), s.dir, s.reserve, s.log)
	// The index can't be opened without writing a little.
	if free, err := room.Free(s.dir); err != nil {
		return err
	} else if free < openNeeds && !start.Release() && !s.reserve.Release() {
		return fmt.Errorf("%w: %s has %d KiB left, and opening it takes a little more", ErrFull, s.dir, free>>10)
	}
	if err := os.MkdirAll(filepath.Join(s.dir, packsName), 0o700); err != nil {
		return err
	}
	list, err := os.ReadDir(filepath.Join(s.dir, packsName))
	if err != nil {
		return err
	}
	for _, e := range list {
		var id uint32
		if n, err := fmt.Sscanf(e.Name(), "%08x.pack", &id); n != 1 || err != nil || id == 0 {
			continue
		}
		f, err := os.OpenFile(s.packPath(id), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		s.packs[id] = &pack{id: id, f: f}
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		s.packs[id].size = fi.Size()
	}

	index := filepath.Join(s.dir, indexName)
	_, err = os.Stat(index)
	anew := errors.Is(err, fs.ErrNotExist)
	if s.db, err = openIndex(index, cmp.Or(s.o.CacheBytes, indexCache), packsFirst{s.files, s}, s.log); err != nil {
		if !pebble.IsCorruptionError(err) && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("chunkstore: opening the index: %w", err)
		}
		s.log.Error("the index of chunks is damaged and is made again", "disk", s.dir, "error", err)
		if err := os.RemoveAll(index); err != nil {
			return err
		}
		anew = true
		if s.db, err = openIndex(index, cmp.Or(s.o.CacheBytes, indexCache), packsFirst{s.files, s}, s.log); err != nil {
			return err
		}
	}
	if err := start.Refill(); err != nil && !room.Lacks(err) {
		return err
	}
	if anew && len(s.packs) > 0 {
		s.log.Warn("reading every pack to make the index", "disk", s.dir, "packs", len(s.packs))
	}
	return s.recover()
}

// openNeeds is much more than opening an index writes, but for one that is made
// again.
const openNeeds = 1 << 20

// recover brings the index up to date with the packs.
func (s *store) recover() error {
	var known place // the index has everything before
	if v, c, err := s.db.Get(keyAt); err == nil {
		s.safe = place{binary.BigEndian.Uint32(v), int64(binary.BigEndian.Uint64(v[4:]))}
		known = place{binary.BigEndian.Uint32(v[12:]), int64(binary.BigEndian.Uint64(v[16:]))}
		c.Close()
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return err
	}
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: []byte("p"), UpperBound: []byte("q")})
	if err != nil {
		return err
	}
	missing := false
	var old [][]byte
	for ok := it.First(); ok; ok = it.Next() {
		v, err := it.ValueAndErr()
		if err != nil {
			return errors.Join(err, it.Close())
		}
		u := use{int64(binary.BigEndian.Uint64(v)), int64(binary.BigEndian.Uint64(v[8:])), int64(binary.BigEndian.Uint64(v[16:]))}
		id := binary.BigEndian.Uint32(it.Key()[1:])
		if p := s.packs[id]; p != nil {
			p.use, p.dels = u, map[uint32]int64{}
			for v = v[24:]; len(v) > 0; v = v[12:] {
				p.dels[binary.BigEndian.Uint32(v)] = int64(binary.BigEndian.Uint64(v[4:]))
			}
			s.total.data += u.data
			s.total.chunks += u.chunks
		} else {
			if u.chunks > 0 {
				missing = true
			}
			old = append(old, slices.Clone(it.Key()))
		}
	}
	if err := it.Close(); err != nil {
		return err
	}
	for _, k := range old {
		if err := s.db.Delete(k, pebble.NoSync); err != nil {
			return err
		}
	}

	ids := slices.Sorted(maps.Keys(s.packs))
	from, damaged := s.safe, missing
	// What is read here is only in the system's memory perhaps, and the index
	// mustn't have it on the disk before the packs do.
	for _, id := range ids {
		if id >= from.pack {
			if err := flush(s.packs[id].f); err != nil {
				return err
			}
		}
	}
	// Until all is done the index says of itself how far it ever was, or a second
	// start after a crash in here wouldn't look for what the packs lack.
	reached := known
	reach := func(p place) {
		if reached.before(p) {
			reached = p
		}
	}
	seen := map[place]bool{}
	begun, records := time.Now(), 0
	// A stamp that was kept from an old pack can come after the deletion of the
	// one before it. So what has no stamps left is only dropped at the end.
	bare := map[Hash]bool{}
	b := s.newBatch()
	for _, id := range ids {
		p := s.packs[id]
		at := int64(0)
		if id < from.pack {
			continue
		} else if id == from.pack {
			at = from.at
		}
		if at > p.size {
			damaged = true
			continue
		}
		end, skipped, err := scan(p.f, id, at, func(at int64, r *record) error {
			records++
			reach(place{id, at + r.length()})
			if r.hasData() {
				seen[place{id, at + r.length() - int64(r.size)}] = from != place{}
			}
			if err := b.replay(place{id, at}, r, !(place{id, at}).before(known)); err != nil {
				return err
			}
			if e := b.now[r.hash]; e != nil && len(e.stamps) == 0 {
				bare[r.hash] = true
			} else {
				delete(bare, r.hash)
			}
			if len(b.now) >= 10000 {
				err := b.commit(s.safe, reached)
				b = s.newBatch()
				return err
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("chunkstore: reading %s: %w", p.f.Name(), err)
		}
		if skipped > 0 || end < p.size {
			damaged = true
			s.log.Warn("part of a pack can't be read", "pack", p.f.Name(), "skipped", skipped, "at_the_end", p.size-end)
		}
		if end < p.size {
			// Nothing after end is a record: what was being written.
			if err := p.f.Truncate(end); err != nil {
				return err
			}
			if err := flush(p.f); err != nil {
				return err
			}
			p.size = end
		}
	}
	if p := s.packs[known.pack]; p != nil && known.at > p.size {
		damaged = true
		s.log.Warn("a pack ends before what the index has of it", "pack", p.f.Name(), "size", p.size, "index", known.at)
	}
	for h := range bare {
		if _, err := b.get(h); err != nil {
			return err
		}
		b.now[h] = nil
	}
	if err := b.commit(s.safe, reached); err != nil {
		return err
	}
	if damaged && from != (place{}) {
		if err := s.dropUnseen(from, reached, seen); err != nil {
			return err
		}
	}
	if n := len(ids); n > 0 {
		s.mu.Lock() // the index may be being written out
		s.cur = s.packs[ids[n-1]]
		s.safe = place{s.cur.id, s.cur.size}
		s.mu.Unlock()
	} else if err := s.roll(); err != nil {
		return err
	}
	if err := s.newBatch().commit(s.safe, s.safe); err != nil {
		return err
	}
	if records > 0 || damaged {
		s.log.Info("read what the index lacked", "disk", s.dir, "records", records, "took", time.Since(begun).Round(time.Millisecond))
		if err := s.files.Do(s.db.Flush); err != nil && !room.Lacks(err) {
			return err // without room it is only read again next time
		}
	}
	return nil
}

// dropUnseen removes chunks from the index that aren't in the packs: a power
// cut took them before they were flushed.
func (s *store) dropUnseen(from, reached place, seen map[place]bool) error {
	b, n := s.newBatch(), 0
	err := entries(s.db, []byte("c"), func(h Hash, e *entry) (bool, error) {
		at, p := place{e.pack, int64(e.at)}, s.packs[e.pack]
		if e.pack == 0 || p != nil && at.at+int64(e.size) <= p.size && (at.before(from) || seen[at]) {
			return true, nil
		}
		n++
		b.old[h], b.now[h] = e, nil
		return true, nil
	})
	if err != nil {
		return err
	}
	if n > 0 {
		s.log.Warn("chunks were lost, and will be copied from elsewhere", "disk", s.dir, "chunks", n)
	}
	return b.commit(s.safe, reached)
}

// batch collects changes to the index that go together.
type batch struct {
	s    *store
	old  map[Hash]*entry
	now  map[Hash]*entry
	dels map[uint32]map[uint32]int64 // to be added to each pack's
}

func (s *store) newBatch() *batch {
	return &batch{s: s, old: map[Hash]*entry{}, now: map[Hash]*entry{}, dels: map[uint32]map[uint32]int64{}}
}

func (b *batch) get(h Hash) (*entry, error) {
	if e, ok := b.now[h]; ok {
		return e, nil
	}
	e, err := b.s.lookup(b.s.db, h)
	if err == nil {
		b.old[h], b.now[h] = e, e
	}
	return e, err
}

// deletion counts one in pack in, of what was in pack of.
func (b *batch) deletion(in, of uint32) {
	if b.dels[in] == nil {
		b.dels[in] = map[uint32]int64{}
	}
	b.dels[in][of]++
}

// replay does again what a record says. It is new when the index can't have it.
func (b *batch) replay(at place, r *record, isNew bool) error {
	e, err := b.get(r.hash)
	if err != nil {
		return err
	}
	switch r.kind {
	case kindData, kindPacked:
		for i := range r.stamps {
			r.stamps[i].pack = at.pack
		}
		b.now[r.hash] = &entry{pack: at.pack, at: uint32(at.at + r.length() - int64(r.size)), size: r.size, packed: r.kind == kindPacked, stamps: r.stamps}
	case kindStamp:
		if e != nil {
			r.stamps[0].pack = at.pack
			b.now[r.hash] = e.without(r.stamps[0].stamp).with(r.stamps[0])
		}
	case kindDelete:
		if e != nil {
			b.now[r.hash] = e.without(r.stamps[0].stamp)
		}
		if isNew {
			b.deletion(at.pack, r.size)
		}
	}
	return nil
}

func (e *entry) with(s stamped) *entry {
	n := *e
	n.stamps = append(slices.Clone(e.stamps), s)
	return &n
}

func (e *entry) without(s Stamp) *entry {
	n := *e
	n.stamps = slices.DeleteFunc(slices.Clone(e.stamps), func(x stamped) bool { return x.stamp == s })
	return &n
}

// commit writes the changes to the index, with a place before which all is on
// the disk, and one before which it is in the index.
func (b *batch) commit(safe, known place) error {
	s := b.s
	w := s.db.NewBatch()
	defer w.Close()
	uses := map[uint32]use{}
	var chunks, data int64
	count := func(id uint32, bytes, data, chunks int64) {
		if u, ok := uses[id]; ok || s.packs[id] != nil {
			if !ok {
				u = s.packs[id].use
			}
			uses[id] = use{u.bytes + bytes, u.data + data, u.chunks + chunks}
		}
	}
	add := func(e *entry, sign int64) {
		if e == nil {
			return
		}
		for _, x := range e.stamps {
			if x.pack != e.pack {
				count(x.pack, sign*(headSize+stampSize), 0, 0)
			}
		}
		if s.packs[e.pack] == nil { // its content is lost
			return
		}
		chunks, data = chunks+sign, data+sign*int64(e.size)
		count(e.pack, sign*(headSize+stampSize+int64(e.size)), sign*int64(e.size), sign)
	}
	for h, e := range b.now {
		old := b.old[h]
		if old == e {
			continue
		}
		add(old, -1)
		add(e, 1)
		var err error
		if e == nil {
			err = w.Delete(chunkKey(h), nil)
		} else {
			err = w.Set(chunkKey(h), e.encode(), nil)
		}
		if err != nil {
			return err
		}
	}
	dels := map[uint32]map[uint32]int64{}
	for id, l := range b.dels {
		count(id, 0, 0, 0)
		m := map[uint32]int64{}
		for of, k := range s.packs[id].dels {
			if s.packs[of] != nil {
				m[of] = k
			}
		}
		for of, k := range l {
			m[of] += k
		}
		dels[id] = m
	}
	for id, u := range uses {
		v := binary.BigEndian.AppendUint64(nil, uint64(u.bytes))
		v = binary.BigEndian.AppendUint64(v, uint64(u.data))
		v = binary.BigEndian.AppendUint64(v, uint64(u.chunks))
		m := dels[id]
		if m == nil {
			m = s.packs[id].dels
		}
		for of, k := range m {
			v = binary.BigEndian.AppendUint32(v, of)
			v = binary.BigEndian.AppendUint64(v, uint64(k))
		}
		if err := w.Set(packKey(id), v, nil); err != nil {
			return err
		}
	}
	v := binary.BigEndian.AppendUint32(nil, safe.pack)
	v = binary.BigEndian.AppendUint64(v, uint64(safe.at))
	v = binary.BigEndian.AppendUint32(v, known.pack)
	if err := w.Set(keyAt, binary.BigEndian.AppendUint64(v, uint64(known.at)), nil); err != nil {
		return err
	}
	if err := s.db.Apply(w, pebble.NoSync); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, u := range uses {
		s.packs[id].use = u
	}
	for id, m := range dels {
		s.packs[id].dels = m
	}
	s.total.chunks += chunks
	s.total.data += data
	return nil
}

// roll begins a new pack.
func (s *store) roll() error {
	id := uint32(1)
	if s.cur != nil {
		if err := flush(s.cur.f); err != nil {
			return err
		}
		id = s.cur.id + 1
	}
	f, err := os.OpenFile(s.packPath(id), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syncDir(filepath.Join(s.dir, packsName)); err != nil {
		return errors.Join(err, f.Close(), os.Remove(s.packPath(id)))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = &pack{id: id, f: f}
	s.packs[id] = s.cur
	s.safe = place{id, 0}
	return nil
}

// group is how much is written together at most. All of it goes to one pack, and
// one much larger than others would need more room to be compacted than is kept.
func (s *store) group(most int) int { return min(most, int(s.o.PackSize/8)) }

// writer does all writing, many requests at a time.
func (s *store) writer() {
	for {
		var ops []*op
		select {
		case o := <-s.ops:
			ops = append(ops, o)
		case <-s.quit:
			return
		}
		size := len(ops[0].data)
	more:
		for size < s.group(8<<20) && len(ops) < 1000 {
			select {
			case o := <-s.ops:
				ops = append(ops, o)
				size += len(o.data)
			default:
				break more
			}
		}
		s.writing.Store(time.Now().UnixNano())
		if s.o.write != nil {
			s.o.write()
		}
		err := s.write(ops)
		// Nothing can be deleted without writing that down.
		if errors.Is(err, ErrFull) && !slices.ContainsFunc(ops, func(o *op) bool { return o.kind == opPut }) && s.reserve.Release() {
			err = s.write(ops)
		}
		s.writing.Store(0)
		for _, o := range ops {
			if err != nil {
				o.err = err
			}
			close(o.done)
		}
	}
}

func (s *store) write(ops []*op) error {
	s.mu.RLock()
	broken := s.broken
	s.mu.RUnlock()
	if broken != nil {
		return broken
	}
	is := func(kind byte) bool { return slices.ContainsFunc(ops, func(o *op) bool { return o.kind == kind }) }
	// The index has room in memory only for so much.
	if s.files.Waiting() && !is(opGone) {
		return ErrFull
	}
	if s.cur.size >= s.o.PackSize || is(opRoll) && s.cur.size > 0 {
		if err := s.roll(); err != nil {
			if room.Lacks(err) {
				return ErrFull
			}
			return s.breaks(err)
		}
	}
	p, b := s.cur, s.newBatch()
	at, now := p.size, time.Now().UnixMilli()
	var buf []byte
	bufAt := at
	out := func() error {
		if len(buf) == 0 {
			return nil
		}
		s.writes.Add(1)
		_, err := p.f.WriteAt(buf, bufAt)
		bufAt += int64(len(buf))
		buf = buf[:0]
		return err
	}
	add := func(r *record) error {
		buf = r.appendHead(buf, p.id)
		at += r.length()
		if !r.hasData() {
			return nil
		}
		if len(r.data) < 128<<10 {
			buf = append(buf, r.data...)
			return nil
		}
		if err := out(); err != nil {
			return err
		}
		s.writes.Add(1)
		_, err := p.f.WriteAt(r.data, bufAt)
		bufAt += int64(len(r.data))
		return err
	}
	do := func(o *op) error {
		if o.kind == opGone || o.kind == opRoll {
			return nil // at the end, and before
		}
		e, err := b.get(o.hash)
		if err != nil {
			return err
		}
		data := func(stamps []stamped) error {
			stamps = slices.Clone(stamps)
			for i := range stamps {
				stamps[i].pack = p.id
			}
			r := &record{kind: kindData, hash: o.hash, size: uint32(len(o.data)), stamps: stamps, data: o.data}
			if o.packed {
				r.kind = kindPacked
			}
			err := add(r)
			b.now[o.hash] = &entry{pack: p.id, at: uint32(at - int64(r.size)), size: r.size, packed: o.packed, stamps: stamps}
			return err
		}
		switch o.kind {
		case opPut:
			st := stamped{o.stamp, now, p.id}
			if e == nil {
				return data([]stamped{st})
			}
			if e.pack == 0 || o.fresh && o.from == (place{e.pack, int64(e.at)}) {
				return data(e.with(st).stamps)
			}
			b.now[o.hash] = e.with(st)
			return add(&record{kind: kindStamp, hash: o.hash, stamps: []stamped{st}})
		case opDel:
			if e == nil || !e.has(o.stamp) {
				return nil
			}
			b.deletion(p.id, e.pack)
			if e = e.without(o.stamp); len(e.stamps) == 0 {
				e = nil
			}
			of := b.now[o.hash].pack
			b.now[o.hash] = e
			return add(&record{kind: kindDelete, hash: o.hash, size: of, stamps: []stamped{{o.stamp, now, 0}}})
		case opMove, opLose:
			if e == nil || o.from != (place{e.pack, int64(e.at)}) {
				return nil
			}
			if o.kind == opMove {
				return data(e.stamps)
			}
			n := *e
			n.pack, n.at = 0, 0
			b.now[o.hash] = &n
		case kindDelete: // kept from an old pack
			b.deletion(p.id, o.from.pack)
			return add(&record{kind: kindDelete, hash: o.hash, size: o.from.pack, stamps: []stamped{{o.stamp, now, 0}}})
		case kindStamp:
			if e == nil {
				return nil
			}
			i := slices.IndexFunc(e.stamps, func(x stamped) bool { return x.stamp == o.stamp && x.pack == o.from.pack })
			if i < 0 {
				return nil
			}
			n := *e
			n.stamps = slices.Clone(e.stamps)
			n.stamps[i].pack = p.id
			b.now[o.hash] = &n
			return add(&record{kind: kindStamp, hash: o.hash, stamps: []stamped{n.stamps[i]}})
		}
		return nil
	}
	var err error
	for _, o := range ops {
		if err = do(o); err != nil {
			break
		}
	}
	if err == nil {
		err = out()
	}
	if err == nil && s.o.FlushEvery == 0 && at > p.size {
		if err = flush(p.f); err != nil {
			return s.breaks(err)
		}
	}
	if err != nil {
		// Nothing of it is in the index. The next write goes over it.
		if e := p.f.Truncate(p.size); e != nil {
			return s.breaks(errors.Join(err, e))
		}
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
			s.spaceM.Lock()
			s.spaceAt = time.Time{}
			s.spaceM.Unlock()
			return ErrFull
		}
		return err
	}
	s.mu.Lock()
	grown := at - p.size
	p.size = at
	if s.o.FlushEvery == 0 {
		s.safe = place{p.id, at}
	}
	safe := s.safe
	s.mu.Unlock()
	if s.written += grown; s.written >= 16<<20 {
		// Or a flush would find a second's worth at once, and be in the way.
		startWriting(p.f, at-s.written, s.written)
		s.written = 0
	}
	if err := b.commit(safe, place{p.id, at}); err != nil {
		return s.breaks(err)
	}
	for _, o := range ops {
		if o.kind == opGone { // only here, as all this reads packs without mu
			s.mu.Lock()
			delete(s.packs, o.from.pack)
			s.mu.Unlock()
		}
	}
	return nil
}

// breaks ends writing until the store is opened again. After a flush failed,
// another may succeed without the data being there.
func (s *store) breaks(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken == nil {
		s.broken = fmt.Errorf("chunkstore: %s can't be written: %w", s.dir, err)
		s.log.Error("a disk can't be written", "disk", s.dir, "error", err)
	}
	return s.broken
}

func (s *store) flusher() {
	t := time.NewTicker(s.o.FlushEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-s.quit:
			return
		}
		s.flushing.Store(time.Now().UnixNano())
		err := s.flushNow()
		s.flushing.Store(0)
		if err != nil {
			s.breaks(err)
		}
	}
}

func (s *store) Stuck() bool {
	long := func(at int64) bool { return at != 0 && time.Since(time.Unix(0, at)) > s.o.Slow }
	return long(s.writing.Load()) || long(s.flushing.Load())
}

func (s *store) Sync() error {
	if err := s.enter(); err != nil {
		return err
	}
	defer s.closeM.RUnlock()
	if err := s.flushNow(); err != nil {
		return s.breaks(err)
	}
	return nil
}

// flushNow makes all that was written before it durable.
func (s *store) flushNow() error {
	s.mu.RLock()
	if s.cur == nil { // still being opened, and what there is was flushed
		s.mu.RUnlock()
		return nil
	}
	p, at := s.cur, place{s.cur.id, s.cur.size}
	done := s.safe == at
	s.mu.RUnlock()
	if done {
		return nil
	}
	// roll flushes a pack before it begins the next.
	if err := flush(p.f); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.safe.before(at) {
		s.safe = at
	}
	return nil
}

// do hands something to the writer and waits for it, though not for a disk that
// hangs. Then it may be done later.
func (s *store) do(o *op) error {
	o.done = make(chan struct{})
	t := time.NewTimer(s.o.Slow)
	defer t.Stop()
	ops := s.ops
	for {
		select {
		case ops <- o:
			ops = nil
		case <-o.done:
			return o.err
		case <-t.C:
			if s.Stuck() {
				return ErrStuck
			}
			t.Reset(time.Second) // there is much to do
		}
	}
}

func (s *store) enter() error {
	s.closeM.RLock()
	if s.closed {
		s.closeM.RUnlock()
		return ErrClosed
	}
	return nil
}

func (s *store) ID() string { return s.id }

func (s *store) Put(h Hash, data []byte) (Stamp, error) { return s.put(h, data, false) }

func (s *store) PutPacked(h Hash, b []byte) (Stamp, error) { return s.put(h, b, true) }

func (s *store) put(h Hash, data []byte, packed bool) (Stamp, error) {
	if len(data) > MaxSize {
		return Stamp{}, ErrTooLarge
	}
	var k *known
	if !h.isAnd(data, packed, func(content []byte) {
		if len(content) >= sumsFrom {
			k = know(h, content, data, packed)
		}
	}) {
		return Stamp{}, ErrMismatch
	}
	if err := s.enter(); err != nil {
		return Stamp{}, err
	}
	defer s.closeM.RUnlock()
	if _, free, err := s.space(); err != nil {
		return Stamp{}, err
	} else if n := int64(len(data)); free < s.coming.Add(n) {
		s.coming.Add(-n)
		return Stamp{}, ErrFull
	} else {
		defer s.coming.Add(-n)
	}
	o := &op{kind: opPut, hash: h, data: data, packed: packed, stamp: newStamp()}
	// Content that is there already has to be good to be relied on.
	switch _, _, at, err := s.checked(h); {
	case errors.Is(err, ErrCorrupt):
		o.fresh, o.from = true, at
	case err != nil && !errors.Is(err, ErrNotFound):
		return Stamp{}, err
	}
	err := s.do(o)
	if err == nil && k != nil {
		s.sums.put(h, k)
	}
	return o.stamp, err
}

// stored calls fn with where a chunk is, and with the file, which stays open that
// long. e is nil if the chunk isn't there or its content was lost.
func (s *store) stored(h Hash, fn func(e *entry, f *os.File) error) (e *entry, err error) {
	var missing place // whose pack wasn't there
	for {
		e, err := s.lookup(s.db, h)
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, ErrNotFound
		}
		if e.pack == 0 {
			return nil, ErrCorrupt
		}
		s.mu.RLock()
		p := s.packs[e.pack]
		s.mu.RUnlock()
		gone := p == nil
		if !gone {
			p.mu.RLock()
			if gone = p.gone; gone {
				p.mu.RUnlock()
			}
		}
		if gone {
			// Moved meanwhile. The index knows of that before a pack goes, so the
			// same place again means that the pack was lost.
			at := place{e.pack, int64(e.at)}
			if at == missing {
				return nil, ErrCorrupt
			}
			missing = at
			continue
		}
		err = fn(e, p.f)
		p.mu.RUnlock()
		return e, err
	}
}

// read returns a chunk's content, and what is stored for it.
func (s *store) read(h Hash) (data, b []byte, packed bool, at place, err error) {
	if b, packed, at, err = s.raw(h); err != nil {
		return nil, nil, false, at, err
	}
	if data, err = content(b, packed); err != nil || Sum(data) != h {
		return nil, nil, false, at, ErrCorrupt
	}
	return data, b, packed, at, nil
}

// checked is read without the content, for who needs to know that it is right.
func (s *store) checked(h Hash) (b []byte, packed bool, at place, err error) {
	if b, packed, at, err = s.raw(h); err == nil && !h.is(b, packed) {
		return nil, false, at, ErrCorrupt
	}
	return b, packed, at, err
}

// raw returns what is stored for a chunk, not looked at.
func (s *store) raw(h Hash) (b []byte, packed bool, at place, err error) {
	e, err := s.stored(h, func(e *entry, f *os.File) error {
		b = make([]byte, e.size, e.size+1)
		s.reads.Add(1)
		_, err := f.ReadAt(b, int64(e.at))
		return err
	})
	if e == nil {
		return nil, false, at, err
	}
	at = place{e.pack, int64(e.at)}
	if err != nil {
		return nil, false, at, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	return b, e.packed, at, nil
}

func (s *store) Get(h Hash) ([]byte, error) {
	if err := s.enter(); err != nil {
		return nil, err
	}
	defer s.closeM.RUnlock()
	b, _, _, _, err := s.read(h)
	return b, err
}

func (s *store) GetPacked(h Hash) (b []byte, packed bool, err error) {
	if err := s.enter(); err != nil {
		return nil, false, err
	}
	defer s.closeM.RUnlock()
	b, packed, _, err = s.checked(h)
	return b, packed, err
}

func (s *store) Has(h Hash, st Stamp) (bool, error) {
	if err := s.enter(); err != nil {
		return false, err
	}
	defer s.closeM.RUnlock()
	e, err := s.lookup(s.db, h)
	return e != nil && e.has(st), err
}

func (s *store) Delete(h Hash, st Stamp) error {
	if err := s.enter(); err != nil {
		return err
	}
	defer s.closeM.RUnlock()
	err := s.do(&op{kind: opDel, hash: h, stamp: st})
	if e, _ := s.lookup(s.db, h); e == nil {
		s.sums.forget(h) // or parts were still read from where it was
	}
	return err
}

func (s *store) List(after Hash, max int) (list []Info, err error) {
	if err := s.enter(); err != nil {
		return nil, err
	}
	defer s.closeM.RUnlock()
	from := chunkKey(after)
	if after != (Hash{}) {
		from = append(from, 0)
	}
	err = entries(s.db, from, func(h Hash, e *entry) (bool, error) {
		for _, x := range e.stamps {
			list = append(list, Info{Hash: h, Stamp: x.stamp, Size: e.size, StoredAt: x.at})
		}
		return len(list) < max, nil
	})
	return list, err
}

// space returns how much there is for chunks in all, and how much is left. That
// is less than nothing if what is to be left free isn't.
func (s *store) space() (total uint64, free int64, err error) {
	s.spaceM.Lock()
	defer s.spaceM.Unlock()
	if time.Since(s.spaceAt) > 500*time.Millisecond {
		if s.spaceT, s.spaceF, err = diskSpace(s.dir); err != nil {
			return 0, 0, err
		}
		if s.o.Limit > 0 {
			s.spaceI = s.db.Metrics().DiskSpaceUsage()
			if s.reserve.There() {
				s.spaceI += s.reserved
			}
			l, _ := os.ReadDir(filepath.Join(s.dir, CopiesDir))
			for _, e := range l {
				if fi, err := e.Info(); err == nil {
					s.spaceI += uint64(fi.Size())
				}
			}
		}
		s.spaceAt = time.Now()
	}
	total, free = s.spaceT, int64(s.spaceF)-int64(s.o.MinFree)
	if s.reserve.There() {
		free += int64(s.reserved)
	}
	if s.files.Waiting() {
		free = min(free, -1)
	}
	if limit := s.o.Limit; limit > 0 {
		used := int64(s.spaceI)
		if s.o.Others != nil {
			used += s.o.Others()
		}
		s.mu.RLock()
		for _, p := range s.packs {
			used += p.size
		}
		s.mu.RUnlock()
		// Compacting writes what is needed of a pack before that goes.
		total, free = min(total, limit), min(free, int64(limit-min(uint64(s.o.PackSize), limit/10))-used)
	}
	return total, free, nil
}

func (s *store) Room(n int) error {
	if err := s.enter(); err != nil {
		return err
	}
	defer s.closeM.RUnlock()
	if _, free, err := s.space(); err != nil {
		return err
	} else if free < int64(n)+s.coming.Load() {
		return ErrFull
	}
	return nil
}

func (s *store) Usage() (u Usage, err error) {
	if err := s.enter(); err != nil {
		return u, err
	}
	defer s.closeM.RUnlock()
	var free int64
	if u.Total, free, err = s.space(); err != nil {
		return u, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	u.Used, u.Chunks = uint64(s.total.data), s.total.chunks
	u.Reads, u.Writes = s.reads.Load(), s.writes.Load()
	// What only compacting gives back is as good as free. That of the pack
	// being written to as well: without it a disk that chunks were moved off
	// would look as full as before.
	// To add it up takes milliseconds when many packs have deletions in many
	// others, and this is asked for each chunk stored: then it is kept a while.
	s.slackM.Lock()
	if now := time.Now(); !now.Before(s.slackTo) {
		s.slack = 0
		for _, p := range s.packs {
			// Of a pack with less, nothing would come.
			if d := p.size - s.needed(p); d > 0 && (p == s.cur || float64(d) >= worthLast*float64(p.size)) {
				s.slack += d
			}
		}
		took := time.Since(now)
		s.slackTo = now
		if took > 50*time.Microsecond {
			s.slackTo = now.Add(min(200*took, 5*time.Second))
		}
	}
	free += s.slack
	s.slackM.Unlock()
	u.Free = uint64(max(free, 0))
	return u, s.broken
}

func (s *store) Close() error {
	s.closeM.Lock()
	defer s.closeM.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	close(s.quit)
	s.wg.Wait()
	s.mu.RLock()
	err := s.broken
	s.mu.RUnlock()
	if err == nil {
		if err = s.flushNow(); err == nil {
			err = s.newBatch().commit(s.safe, s.safe)
		}
	}
	err = errors.Join(err, s.files.Do(func() error { return errors.Join(s.db.Flush(), s.db.Close()) }))
	if errors.Is(err, room.ErrNone) {
		// All that is in the packs too. It is read again at the next start.
		s.log.Warn("the index couldn't be written, as the disk is full", "disk", s.dir)
	}
	for _, p := range s.packs {
		p.f.Close()
	}
	return errors.Join(err, s.lock.Close())
}

// worth is how much of a pack has to be unused for it to be compacted: half,
// and less when the disk is filling up.
func (s *store) worth() float64 {
	total, free, err := s.space()
	if err != nil || total == 0 {
		return 0.5
	}
	switch left := float64(free) / float64(total); {
	case left > 0.2:
		return 0.5
	case left > 0.1:
		return 0.25
	case left > 0.03:
		return 0.1
	}
	return worthLast
}

// worthLast is for a disk that is full. To get a byte back then takes writing 20.
const worthLast = 0.05

// spare is how much compacting can write. What is always left free is for that.
func (s *store) spare() int64 {
	_, free, err := diskSpace(s.dir)
	if err != nil || s.files.Waiting() {
		return 0
	}
	n := int64(free)
	if s.o.Limit > 0 {
		if _, f, err := s.space(); err == nil {
			// A pack, and as the index may have grown over the limit since, some more.
			n = min(n, f+int64(min(uint64(s.o.PackSize), s.o.Limit/10))*5/4)
		}
	}
	return max(n, 0)
}

func (s *store) Reclaim(ctx context.Context) error {
	s.reclM.Lock()
	defer s.reclM.Unlock()
	rolled := false
	for {
		if err := s.enter(); err != nil {
			return err
		}
		worth, spare := s.worth(), s.spare()
		var p *pack
		most, tight := 0.0, int64(0)
		s.mu.RLock()
		for _, x := range s.packs {
			if x == s.cur || x.size == 0 {
				continue
			}
			need := s.needed(x)
			d := 1 - float64(need)/float64(x.size)
			switch {
			case d < worth:
			case need > spare:
				// Another one that fits makes room for it.
				tight += x.size - need
			case d > most:
				p, most = x, d
			}
		}
		// The pack being written to may never fill on a disk that is full, and
		// what is deleted from it wouldn't come back.
		dead := s.cur.size - s.needed(s.cur)
		roll := p == nil && !rolled && spare > 0 && worth < 0.5 && dead > s.o.PackSize/16 && float64(dead) >= worth*float64(s.cur.size)
		s.mu.RUnlock()
		var err error
		switch {
		case p != nil:
			err = s.compact(ctx, p)
		case roll:
			rolled = true
			err = s.do(&op{kind: opRoll})
		case tight > 0 && time.Since(s.noRoom) > 10*time.Minute:
			s.noRoom = time.Now()
			s.log.Warn("there isn't room to compact, which would free some", "disk", s.dir, "would_free", tight, "free", spare)
		}
		s.closeM.RUnlock()
		if p == nil && !roll || err != nil {
			if s.reserve != nil && err == nil {
				err = s.reserve.Restore(s.o.MinFree)
			}
			return err
		}
	}
}

// compact moves what is needed out of a pack and removes it.
func (s *store) compact(ctx context.Context, p *pack) error {
	begun := time.Now()
	var ops []*op
	size := 0
	send := func() error {
		var err error
		for _, o := range ops {
			o.done = make(chan struct{})
			s.ops <- o
		}
		for _, o := range ops {
			<-o.done
			err = errors.Join(err, o.err)
		}
		ops, size = nil, 0
		return err
	}
	s.mu.RLock()
	was, exists := s.needed(p), func(id uint32) bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.packs[id] != nil && id != p.id
	}
	s.mu.RUnlock()
	_, _, err := scan(p.f, p.id, 0, func(at int64, r *record) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch r.kind {
		case kindData, kindPacked:
			from := place{p.id, at + r.length() - int64(r.size)}
			e, err := s.lookup(s.db, r.hash)
			if err != nil {
				return err
			}
			if e == nil || (place{e.pack, int64(e.at)}) != from {
				return nil
			}
			o := &op{kind: opMove, hash: r.hash, data: slices.Clone(r.data), packed: r.kind == kindPacked, from: from}
			if !r.hash.is(o.data, o.packed) {
				o.kind = opLose
			}
			ops, size = append(ops, o), size+len(o.data)
		case kindStamp:
			e, err := s.lookup(s.db, r.hash)
			if err != nil {
				return err
			}
			if e != nil && e.pack != p.id && slices.ContainsFunc(e.stamps, func(x stamped) bool { return x.stamp == r.stamps[0].stamp && x.pack == p.id }) {
				ops = append(ops, &op{kind: kindStamp, hash: r.hash, stamp: r.stamps[0].stamp, from: place{p.id, 0}})
			}
		case kindDelete:
			// Without it, making the index anew would bring the stamp back.
			if exists(r.size) {
				ops = append(ops, &op{kind: kindDelete, hash: r.hash, stamp: r.stamps[0].stamp, from: place{r.size, 0}})
			}
		}
		if size >= s.group(4<<20) || len(ops) >= 200 {
			return send()
		}
		return nil
	})
	if err == nil {
		err = send()
	}
	if err != nil {
		return err
	}
	s.mu.RLock()
	left := p.use.chunks
	s.mu.RUnlock()
	if left > 0 {
		// Damage kept some from being found.
		if err := entries(s.db, []byte("c"), func(h Hash, e *entry) (bool, error) {
			if e.pack == p.id {
				ops = append(ops, &op{kind: opLose, hash: h, from: place{e.pack, int64(e.at)}})
			}
			return true, nil
		}); err != nil {
			return err
		}
		s.log.Warn("some chunks of a pack can't be read", "pack", p.f.Name(), "chunks", len(ops))
		for all := ops; len(all) > 0; {
			ops = all[:min(len(all), 200)]
			all = all[len(ops):]
			if err := send(); err != nil {
				return err
			}
		}
	}
	// The copies have to be on the disk before the originals go.
	if err := s.flushNow(); err != nil {
		return s.breaks(err)
	}
	// With what is moved in the index on the disk, a start needn't look for it.
	// Without room for that it has to wait: this pack going may be what makes some.
	if err := s.files.Do(s.db.Flush); err != nil && !room.Lacks(err) {
		return err
	}
	ops = []*op{{kind: opGone, from: place{p.id, 0}}}
	if err := send(); err != nil {
		return err
	}
	p.mu.Lock()
	p.gone = true
	err = errors.Join(os.Remove(p.f.Name()), p.f.Close())
	p.mu.Unlock()
	err = errors.Join(err, s.db.Delete(packKey(p.id), pebble.NoSync))
	s.log.Info("compacted a pack", "disk", s.dir, "pack", p.id, "size", p.size, "kept", was, "took", time.Since(begun).Round(time.Millisecond))
	return err
}
