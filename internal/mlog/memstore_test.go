package mlog

import (
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
)

var errDead = errors.New("the process is gone")

// memStorage is a disk that outlives the process using it. dead makes a crashed
// process's later writes fail.
type memStorage struct {
	mu      sync.Mutex
	exists  bool
	hs      HardState
	base    Position
	entries []Entry
	wit     map[string]Witness
	dead    bool
	full    bool // there is no room for anything
	stuck   bool // it doesn't answer
	// after is the disk as it is when a write that was given up got there all the
	// same. The next write goes over it. Who opens the disk before that finds it.
	after *memStorage

	// What a power cut leaves for certain.
	wasBase    Position
	wasEntries []Entry
	wasWit     map[string]Witness
}

// flush is what a real disk does in the background, and when more has to be
// on it at once.
func (s *memStorage) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dead && !s.stuck {
		s.flushL()
		if s.after != nil {
			s.after.flushL()
		}
	}
}
func (s *memStorage) flushL() {
	s.wasBase, s.wasEntries, s.wasWit = s.base, slices.Clone(s.entries), maps.Clone(s.wit)
}

func (s *memStorage) Flushed() Position {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.wasEntries) == 0 {
		return s.wasBase
	}
	return s.wasEntries[len(s.wasEntries)-1].pos()
}

// powerCut is what is found on the disk after one: what was flushed, perhaps
// with some of what was written later.
func (s *memStorage) powerCut(extra func(int) int) *memStorage {
	c := s.copy()
	now := c.entries
	c.base, c.entries = s.wasBase, slices.Clone(s.wasEntries)
	if n := len(now) - len(c.entries); s.base == s.wasBase && n >= 0 && extra(2) == 0 {
		c.entries = now
		if n > 0 && slices.EqualFunc(now[:len(s.wasEntries)], s.wasEntries, func(a, b Entry) bool { return a.pos() == b.pos() }) {
			c.entries = now[:len(s.wasEntries)+extra(n+1)]
		}
	}
	if s.wasWit != nil {
		c.wit = maps.Clone(s.wasWit)
	}
	if c.exists {
		c.hs.Tail = !c.hs.Recovering || c.hs.Tail
		c.hs.Recovering = true
	}
	c.flush()
	return c
}

func newMemStorage() *memStorage { return &memStorage{wit: map[string]Witness{}} }

func (s *memStorage) copy() *memStorage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.after != nil {
		s = s.after
	}
	return &memStorage{full: s.full, stuck: s.stuck, exists: s.exists, hs: s.hs, base: s.base, entries: slices.Clone(s.entries), wit: maps.Clone(s.wit),
		wasBase: s.wasBase, wasEntries: s.wasEntries, wasWit: s.wasWit}
}

// Room has a disk that isn't full have little, which is no reason not to write.
func (s *memStorage) Room() Room {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.full {
		return None
	}
	return Little
}
func (s *memStorage) fill(full bool) { s.mu.Lock(); s.full = full; s.mu.Unlock() }
func (s *memStorage) hang(is bool)   { s.mu.Lock(); s.stuck = is; s.mu.Unlock() }

// can says why something can't be written. With a disk that hangs, it does what is
// to be done to a copy of the disk.
func (s *memStorage) can(do func(*memStorage) error) error {
	switch {
	case s.dead:
		return errDead
	case s.full:
		return ErrNoRoom
	case s.stuck && s.after == nil:
		c := &memStorage{exists: s.exists, hs: s.hs, base: s.base, entries: slices.Clone(s.entries), wit: maps.Clone(s.wit),
			wasBase: s.wasBase, wasEntries: s.wasEntries, wasWit: s.wasWit}
		if err := do(c); err == nil {
			c.stuck, s.after = true, c
		}
		return ErrStuck
	case s.stuck:
		return ErrStuck
	}
	s.after = nil
	return nil
}
func (s *memStorage) kill() { s.mu.Lock(); s.dead = true; s.mu.Unlock() }
func (s *memStorage) Load() (HardState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hs, s.exists, nil
}
func (s *memStorage) SaveHard(h HardState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.can(func(c *memStorage) error { return c.SaveHard(h) }); err != nil {
		return err
	}
	if h.Promised < s.hs.Promised {
		panic("promise went down")
	}
	s.hs, s.exists = h, true
	s.flushL()
	return nil
}
func (s *memStorage) lastL() Position {
	if len(s.entries) == 0 {
		return s.base
	}
	return s.entries[len(s.entries)-1].pos()
}
func (s *memStorage) Append(es []Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.can(func(c *memStorage) error { return c.Append(es) }); err != nil {
		return err
	}
	if es[0].Index <= s.base.Index || es[0].Index > s.lastL().Index+1 {
		panic(fmt.Sprintf("append at %d, log is %v..%v", es[0].Index, s.base, s.lastL()))
	}
	for i := 1; i < len(es); i++ {
		if es[i].Index != es[i-1].Index+1 || es[i].Epoch < es[i-1].Epoch {
			panic("entries out of order")
		}
	}
	s.entries = append(slices.Clone(s.entries[:es[0].Index-s.base.Index-1]), es...)
	if slices.ContainsFunc(es, func(e Entry) bool { return e.Set }) {
		s.flushL()
	}
	return nil
}
func (s *memStorage) Read(i uint64, maxBytes int) ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i <= s.base.Index || i > s.lastL().Index {
		return nil, nil
	}
	es := s.entries[i-s.base.Index-1:]
	return slices.Clone(es[:min(len(es), 7)]), nil
}
func (s *memStorage) EpochAt(i uint64) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i == s.base.Index {
		return s.base.Epoch, true
	}
	if i < s.base.Index || i > s.lastL().Index {
		return 0, false
	}
	return s.entries[i-s.base.Index-1].Epoch, true
}
func (s *memStorage) Last() Position { s.mu.Lock(); defer s.mu.Unlock(); return s.lastL() }
func (s *memStorage) Base() Position { s.mu.Lock(); defer s.mu.Unlock(); return s.base }
func (s *memStorage) Compact(i uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.can(func(c *memStorage) error { return c.Compact(i) }); err != nil {
		return err
	}
	if i <= s.base.Index {
		return nil
	}
	k := i - s.base.Index
	s.base = s.entries[k-1].pos()
	s.entries = slices.Clone(s.entries[k:])
	s.flushL()
	return nil
}
func (s *memStorage) Reset(b Position) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.can(func(c *memStorage) error { return c.Reset(b) }); err != nil {
		return err
	}
	s.base, s.entries = b, nil
	s.flushL()
	return nil
}
func (s *memStorage) SaveWitness(p string, w Witness) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.can(func(c *memStorage) error { return c.SaveWitness(p, w) }); err != nil {
		return err
	}
	s.wit[p] = w
	return nil
}
func (s *memStorage) Witness(p string) (Witness, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.wit[p]
	return w, ok
}

// memState is a set of the changes applied, and a check, shared by all
// masters, that they all apply the same ones in the same order.
type memState struct {
	mu    sync.Mutex
	at    Position
	ids   map[string]bool
	set   Stated
	orac  *oracle
	dead  bool
	disk  *memState // what a power cut leaves
	ahead []Entry   // worked on ahead
}

func (s *memState) powerCut() *memState {
	s.mu.Lock()
	d := s.disk
	s.mu.Unlock()
	if d == nil {
		d = &memState{ids: map[string]bool{}, orac: s.orac}
	}
	c := d.copy()
	c.disk = c.copy()
	return c
}

type oracle struct {
	mu      sync.Mutex
	entries map[uint64]Entry
	bad     []string
	ahead   int // how often what was worked out ahead was used
	vain    int // and how often it wasn't
}

func (o *oracle) check(e Entry) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if h, ok := o.entries[e.Index]; !ok {
		o.entries[e.Index] = e
	} else if h.Epoch != e.Epoch || string(h.Data) != string(e.Data) {
		o.bad = append(o.bad, fmt.Sprintf("entry %d applied as %v %q and as %v %q", e.Index, h.Epoch, h.Data, e.Epoch, e.Data))
	}
}

func (s *memState) copy() *memState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &memState{at: s.at, ids: maps.Clone(s.ids), set: s.set, orac: s.orac, disk: s.disk}
}
func (s *memState) kill()             { s.mu.Lock(); s.dead = true; s.mu.Unlock() }
func (s *memState) Applied() Position { s.mu.Lock(); defer s.mu.Unlock(); return s.at }
func (s *memState) Set() (Position, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.set.Set.Members == nil {
		return Position{}, nil, nil
	}
	return s.set.At, s.set.Set.encode(), nil
}
func (s *memState) Sync() error {
	c := s.copy()
	s.mu.Lock()
	s.disk = c
	s.mu.Unlock()
	return nil
}

// WorkAhead only sees that it is asked for what comes next. That its outcome is
// forgotten if others come instead is for tests of the state itself.
func (s *memState) WorkAhead(es []Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return errDead
	}
	for i, e := range es {
		if e.Index != s.at.Index+1+uint64(i) {
			s.orac.mu.Lock()
			s.orac.bad = append(s.orac.bad, fmt.Sprintf("working ahead on entry %d after %v", e.Index, s.at))
			s.orac.mu.Unlock()
		}
	}
	s.ahead = es
	return nil
}
func (s *memState) Apply(es []Entry) ([]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return nil, errDead
	}
	if s.ahead != nil {
		s.orac.mu.Lock()
		if slices.EqualFunc(s.ahead, es, func(a, b Entry) bool { return a.pos() == b.pos() }) {
			s.orac.ahead++
		} else {
			s.orac.vain++
		}
		s.orac.mu.Unlock()
		s.ahead = nil
	}
	res := make([]any, len(es))
	for i, e := range es {
		if e.Index != s.at.Index+1 {
			return nil, fmt.Errorf("entry %d after %v", e.Index, s.at)
		}
		s.orac.check(e)
		if e.Set {
			set, err := decodeSet(e.Data)
			if err != nil {
				return nil, err
			}
			s.set = Stated{e.pos(), set}
		} else if e.Data != nil {
			s.ids[string(e.Data)] = true
		}
		s.at = e.pos()
		res[i] = e.Index
	}
	return res, nil
}

type memSnap struct {
	At  Position
	Ids map[string]bool
	Set Stated
}

func (s *memState) Snapshot(w io.Writer) error {
	c := s.copy()
	return gob.NewEncoder(w).Encode(memSnap{c.at, c.ids, c.set})
}
func (s *memState) Restore(r io.Reader) error {
	var m memSnap
	if err := gob.NewDecoder(r).Decode(&m); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return errDead
	}
	if m.At.Index <= s.at.Index {
		return nil // nothing newer
	}
	s.at, s.ids, s.set = m.At, m.Ids, m.Set
	s.disk = &memState{at: m.At, ids: maps.Clone(m.Ids), set: m.Set, orac: s.orac}
	return nil
}
func (s *memState) has(id string) bool { s.mu.Lock(); defer s.mu.Unlock(); return s.ids[id] }
