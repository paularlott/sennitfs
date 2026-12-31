package client

import (
	"context"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// ahead fetches small files before they are asked for, for programs that read
// one after another through whole trees, as copying tools do. It goes by the
// folders that were listed: such programs read the files of each in the order
// they were listed in, and the folders in that order too.
type ahead struct {
	c     *Client
	slots chan struct{}

	mu     sync.Mutex
	first  *listing // in the order they were listed
	last   *listing
	dirs   map[uint64]*listing
	files  map[uint64]spot
	at     spot // read last
	streak int  // how many were read in order
	used   time.Time

	walk walk
}

type listing struct {
	dir        uint64
	list       []uint64
	asked      []bool
	left       int // not asked for
	at         int // what follows the one read last, 0 if none was
	prev, next *listing
}

type spot struct {
	l *listing
	n int
}

const (
	aheadSize   = 64 << 10 // of the biggest file fetched ahead
	aheadFiles  = 64       // how far
	aheadBatch  = 16       // so many are fetched together, if there are
	aheadAtOnce = aheadFiles
	aheadStreak = 4       // begins after so many
	aheadMost   = 200_000 // files listed that are kept in mind
)

func newAhead(c *Client) *ahead {
	return &ahead{c: c, walk: walk{below: map[uint64]bool{}, busy: map[uint64]chan struct{}{}}, slots: make(chan struct{}, aheadAtOnce), dirs: map[uint64]*listing{}, files: map[uint64]spot{}}
}

func (a *ahead) drop(l *listing) {
	if l.prev != nil {
		l.prev.next = l.next
	} else {
		a.first = l.next
	}
	if l.next != nil {
		l.next.prev = l.prev
	} else {
		a.last = l.prev
	}
	delete(a.dirs, l.dir)
	for _, i := range l.list {
		if a.files[i].l == l {
			delete(a.files, i)
		}
	}
}

// listed notes (more of) a folder's files.
func (a *ahead) listed(dir uint64, more bool, list []*meta.Inode) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.used = time.Now()
	l := a.dirs[dir]
	if l != nil && !more {
		if l == a.at.l {
			return // it is being read
		}
		if a.same(l, list) {
			// It keeps its place, as does what is known of what comes after it.
			if l.left == 0 {
				clear(l.asked)
				l.left = len(l.asked)
			}
			return
		}
		a.drop(l)
		l = nil
	}
	for _, i := range list {
		if !aheadWants(i) || l != nil && a.files[i.Ino].l == l {
			continue
		}
		if l == nil {
			l = &listing{dir: dir, prev: a.last}
			if a.last != nil {
				a.last.next = l
			} else {
				a.first = l
			}
			a.last, a.dirs[dir] = l, l
		}
		a.files[i.Ino] = spot{l, len(l.list)}
		l.list, l.asked = append(l.list, i.Ino), append(l.asked, false)
		l.left++
	}
	for len(a.files) > aheadMost && a.first != a.last {
		a.drop(a.first)
	}
}

func aheadWants(i *meta.Inode) bool {
	return i.Kind == meta.File && i.Size != 0 && i.Size <= aheadSize
}

// same says whether a listing begins with the files in list.
func (a *ahead) same(l *listing, list []*meta.Inode) bool {
	n := 0
	for _, i := range list {
		if aheadWants(i) {
			if n == len(l.list) || l.list[n] != i.Ino {
				return false
			}
			n++
		}
	}
	return n > 0
}

// tidy forgets all when nothing was listed for a while.
func (a *ahead) tidy(after time.Duration) {
	if a == nil { // not yet
		return
	}
	a.mu.Lock()
	old := len(a.files) > 0 && time.Since(a.used) > after
	if old {
		a.first, a.last, a.dirs, a.files, a.at, a.streak = nil, nil, map[uint64]*listing{}, map[uint64]spot{}, spot{}, 0
	}
	a.mu.Unlock()
	if old {
		a.walk.mu.Lock()
		a.walk.below, a.walk.todo, a.walk.streak = map[uint64]bool{}, nil, 0
		a.walk.mu.Unlock()
	}
}

// reading is to be called when the start of a file is read.
func (a *ahead) reading(ino uint64) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.files[ino]
	if !ok || s == a.at {
		return
	}
	// By folder, as several can read at once, each in another one.
	if s.n < 2 || s.l.at > 0 && s.n >= s.l.at && s.n < s.l.at+4 {
		a.streak = min(a.streak+1, 2*aheadStreak)
	} else {
		a.streak = max(a.streak-2, 0)
	}
	a.at, s.l.at = s, s.n+1
	if !s.l.asked[s.n] {
		s.l.asked[s.n] = true
		s.l.left--
	}
	if a.streak < aheadStreak {
		return
	}
	// What is next and not asked for, by folder: where files are is asked of the
	// master for many in one at once. So it isn't done for each file read.
	var todo []spot
	n, far, near := s.n+1, 0, aheadFiles
	for l, folders := s.l, 0; l != nil && far < aheadFiles && folders < 100; l, n = l.next, 0 {
		folders++
		for ; l.left > 0 && n < len(l.list) && far < aheadFiles; n++ {
			if far++; !l.asked[n] {
				near = min(near, far)
				todo = append(todo, spot{l, n})
			}
		}
	}
	if len(todo) < aheadBatch && near > aheadBatch {
		return
	}
	slot := func() bool {
		select {
		case a.slots <- struct{}{}:
			return true
		default:
			return false
		}
	}
	for len(todo) > 0 {
		var inos []uint64
		l := todo[0].l
		for len(todo) > 0 && todo[0].l == l && len(inos) <= meta.MaxAlso && slot() {
			l.asked[todo[0].n] = true
			l.left--
			inos, todo = append(inos, l.list[todo[0].n]), todo[1:]
		}
		if len(inos) == 0 {
			return // the others at the next one
		}
		go a.fetch(inos)
	}
}

// fetch puts the content of files in one folder into the memory it is looked for
// in. It has a slot for each.
func (a *ahead) fetch(inos []uint64) {
	c := a.c
	ctx, cancel := c.patience(c.ctx)
	defer cancel()
	first, _, err := c.piecesNear(ctx, inos[0], 0, 4, false, false, inos[1:]...)
	var wg sync.WaitGroup
	defer wg.Wait()
	for n, ino := range inos {
		wg.Go(func() {
			defer func() { <-a.slots }()
			r, err := first, err
			if n > 0 {
				if r = c.mem.places(ino); r == nil {
					r, _, err = c.piecesNear(ctx, ino, 0, 4, false, false)
				} else {
					err = nil
				}
			}
			if err != nil || r.Inode.Size > aheadSize {
				return
			}
			for _, p := range r.Places {
				c.fetch(ctx, p, r.Servers)
			}
		})
	}
}

// walk is for programs that list whole trees: the folders in one that they list
// are listed ahead, as they come next.
type walk struct {
	mu     sync.Mutex
	below  map[uint64]bool // folders seen in listings, and not listed yet
	streak int             // how many of those were listed one after another
	todo   []uint64        // the last one is next
	busy   map[uint64]chan struct{}
}

const (
	walkStreak = 4
	walkAtOnce = 16
	walkMost   = 100_000
	listAhead  = 500 // names to ask for when a second one in a folder is looked for
)

// walked notes that a program listed a folder.
func (a *ahead) walked(dir uint64, list []*meta.Inode) {
	if a == nil {
		return
	}
	w := &a.walk
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.below[dir] {
		w.streak = min(w.streak+1, walkStreak)
	} else {
		w.streak = 0
	}
	delete(w.below, dir)
	if len(w.below) > walkMost || len(w.todo) > walkMost {
		clear(w.below)
		w.todo = nil
	}
	for n := len(list) - 1; n >= 0; n-- {
		if i := list[n]; i.Kind == meta.Dir {
			w.below[i.Ino] = true
			if w.streak >= walkStreak {
				w.todo = append(w.todo, i.Ino)
			}
		}
	}
	for len(w.todo) > 0 && len(w.busy) < walkAtOnce {
		if !a.next() {
			break
		}
	}
}

// next lists one more folder ahead. w.mu is held.
func (a *ahead) next() bool {
	w := &a.walk
	for len(w.todo) > 0 {
		dir := w.todo[len(w.todo)-1]
		w.todo = w.todo[:len(w.todo)-1]
		if !w.below[dir] || w.busy[dir] != nil || a.c.mem.has(dir) && !a.c.mem.removing() {
			continue // listed meanwhile
		}
		done := make(chan struct{})
		w.busy[dir] = done
		go func() {
			ctx, cancel := a.c.patience(a.c.ctx)
			defer cancel()
			var err error
			if !a.c.mem.holdAhead(ctx, dir) && !a.c.mem.has(dir) {
				_, err = a.c.readDir(ctx, dir, "", 2000)
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			delete(w.busy, dir)
			close(done)
			if err != nil {
				w.todo = nil // whoever needs them asks
			}
			a.next()
		}()
		return true
	}
	return false
}

// wait waits for a folder that is just being listed ahead.
func (a *ahead) wait(ctx context.Context, dir uint64) {
	if a == nil {
		return
	}
	a.walk.mu.Lock()
	done := a.walk.busy[dir]
	a.walk.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}
