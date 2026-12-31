package nfs

import (
	"slices"

	"github.com/paularlott/sennitfs/internal/client"
)

// near finds what isn't saved yet of a part of a file, without going through all
// of it: a database can have thousands of small changes waiting. A change's number
// is jn.base plus its place in saving and spans, and never changes.
type near struct {
	top   uint64              // where all of it ends
	again bool                // top has to be found anew
	parts map[uint64][]uint64 // by nearPart bytes: the changes there, in order. nil: not made
	n     int                 // how many are in parts, those saved since included
	most  int                 // with so many parts is made anew
}

const (
	nearPart = 64 << 10
	nearFrom = 64 // fewer changes than this are gone through
)

// append adds what was written. store.mu is held.
func (f *file) append(x client.Span) {
	if f.near.parts != nil {
		f.note(f.jn.base+uint64(len(f.saving)+len(f.spans)), x)
	}
	f.spans = append(f.spans, x)
	f.near.top = max(f.near.top, uint64(x.Off)+uint64(len(x.Data)))
}

// removed is called after some of the oldest changes were taken out.
func (f *file) removed() {
	if !f.dirty() {
		f.near = near{}
		return
	}
	f.near.again = true
}

// end is where the data held ends.
func (f *file) end() uint64 {
	if f.near.again {
		f.near.top, f.near.again = 0, false
		for k := range len(f.saving) + len(f.spans) {
			x := f.nth(k)
			f.near.top = max(f.near.top, uint64(x.Off)+uint64(len(x.Data)))
		}
	}
	return f.near.top
}

// nth is the k-th change that is held, the oldest first.
func (f *file) nth(k int) client.Span {
	if k < len(f.saving) {
		return f.saving[k]
	}
	return f.spans[k-len(f.saving)]
}

// at calls fn with the changes that may be in n bytes from off on, older ones
// first.
func (f *file) at(off, n uint64, fn func(client.Span)) {
	all := len(f.saving) + len(f.spans)
	if n == 0 {
		return
	}
	first, last := off/nearPart, (off+n-1)/nearPart
	if all < nearFrom || last-first >= nearFrom {
		for k := range all {
			fn(f.nth(k))
		}
		return
	}
	if f.near.parts == nil || f.near.n > f.near.most {
		f.near.parts, f.near.n = map[uint64][]uint64{}, 0
		for k := range all {
			f.note(f.jn.base+uint64(k), f.nth(k))
		}
		f.near.most = 2*f.near.n + 1000
	}
	var l []uint64
	for p := first; p <= last; p++ {
		have := f.near.parts[p]
		from, _ := slices.BinarySearch(have, f.jn.base) // those before it are saved
		l = append(l, have[from:]...)
	}
	if last > first {
		slices.Sort(l)
		l = slices.Compact(l)
	}
	for _, k := range l {
		fn(f.nth(int(k - f.jn.base)))
	}
}

func (f *file) note(k uint64, x client.Span) {
	if len(x.Data) == 0 {
		return
	}
	for p := uint64(x.Off) / nearPart; p <= (uint64(x.Off)+uint64(len(x.Data))-1)/nearPart; p++ {
		f.near.parts[p] = append(f.near.parts[p], k)
		f.near.n++
	}
}
