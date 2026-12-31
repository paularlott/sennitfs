package wire

import (
	"slices"
	"strings"
)

// Both sides of a connection agree on how many requests are worked on at once
// and how much may be in them. Who asks keeps to it and waits: a request counts
// from when it is sent until its answer is here, also one that was given up, as
// the other side may still be busy with it. So the reader of a connection never
// has to stop, which would leave pings, cancels and all else unheard.
const (
	mostAtOnce = 1024      // requests that are worked on, of each kind
	mostHeld   = 256 << 20 // bytes in the requests of each kind that have no answer
	// mostWaiting is how many the side that answers keeps besides. Hardly any
	// ever wait there, as an answer is sent a moment before its place is free.
	// Who sends more doesn't keep to this, and the connection ends.
	mostWaiting = mostAtOnce
)

// lane is for the requests of one kind.
type lane struct {
	n     int
	bytes int
	queue []*turn
}

type turn struct {
	size int
	ch   chan struct{} // closed when it is this one's turn, or never will be
	run  func()        // or this is done then
}

const lanes = 2

// laneOf keeps apart what others may be waiting for: the log, and word that a
// gateway has forgotten something. A thousand changes that wait for that would
// otherwise keep it from coming.
func laneOf(path string) int {
	if strings.HasPrefix(path, "/log/") {
		return 1
	}
	switch path {
	case "/master/watch", "/master/hello", "/master/ping", "/master/takeover":
		return 1
	}
	return 0
}

// fits says whether one more can be sent. One alone always can.
func (l *lane) fits(size int) bool {
	return l.n == 0 || l.n < mostAtOnce && l.bytes+size <= mostHeld
}

func (l *lane) take(size int) { l.n++; l.bytes += size }

// give takes one off, and lets those go on that fit now, the first first.
func (l *lane) give(size int) {
	l.n--
	l.bytes -= size
	l.next()
}

func (l *lane) next() {
	for len(l.queue) > 0 && l.fits(l.queue[0].size) {
		t := l.queue[0]
		l.queue[0] = nil
		l.queue = l.queue[1:]
		l.take(t.size)
		close(t.ch)
	}
}

// drop takes one that waits off the queue, and says whether it still did.
func (l *lane) drop(t *turn) bool {
	at := slices.Index(l.queue, t)
	if at < 0 {
		return false
	}
	l.queue = slices.Delete(l.queue, at, at+1)
	l.next() // it may have been in the way
	return true
}
