package client

import (
	"sync"

	"github.com/paularlott/sennit/internal/meta"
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
}

type listing struct {
	dir        uint64
	list       []uint64
	asked      []bool
	left       int // not asked for
	prev, next *listing
}

type spot struct {
	l *listing
	n int
}

const (
	aheadSize   = 64 << 10 // of the biggest file fetched ahead
	aheadFiles  = 48       // how far
	aheadStreak = 4        // begins after so many
	aheadMost   = 200_000  // files listed that are kept in mind
)

func newAhead(c *Client) *ahead {
	return &ahead{c: c, slots: make(chan struct{}, 16), dirs: map[uint64]*listing{}, files: map[uint64]spot{}}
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
	l := a.dirs[dir]
	if l != nil && !more {
		if l == a.at.l {
			return // it is being read
		}
		a.drop(l)
		l = nil
	}
	for _, i := range list {
		if i.Kind != meta.File || i.Size == 0 || i.Size > aheadSize {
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
	if s.l == a.at.l && s.n > a.at.n && s.n <= a.at.n+4 || s.l != a.at.l && s.n < 2 {
		a.streak = min(a.streak+1, 2*aheadStreak)
	} else {
		a.streak = max(a.streak-2, 0)
	}
	a.at = s
	if !s.l.asked[s.n] {
		s.l.asked[s.n] = true
		s.l.left--
	}
	if a.streak < aheadStreak {
		return
	}
	n, far := s.n+1, 0
	for l, folders := s.l, 0; l != nil && far < aheadFiles && folders < 100; l, n = l.next, 0 {
		folders++
		for ; l.left > 0 && n < len(l.list) && far < aheadFiles; n++ {
			far++
			if l.asked[n] {
				continue
			}
			select {
			case a.slots <- struct{}{}:
			default:
				return // at the next one
			}
			l.asked[n] = true
			l.left--
			go a.fetch(l.list[n])
		}
	}
}

// fetch puts a file's content into the memory it is looked for in.
func (a *ahead) fetch(ino uint64) {
	defer func() { <-a.slots }()
	c := a.c
	ctx, cancel := c.patience(c.ctx)
	defer cancel()
	r, _, err := c.pieces(ctx, ino, 0, 4, false)
	if err != nil || r.Inode.Size > aheadSize {
		return
	}
	for _, p := range r.Places {
		c.read(ctx, p, r.Servers)
	}
}
