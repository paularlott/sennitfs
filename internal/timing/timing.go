// Package timing counts how often things are done and how long they take.
package timing

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Op is one kind of thing. Its zero value is ready.
type Op struct{ n, ns atomic.Int64 }

var all sync.Map // name: *Op

// Of returns the one with a name, which may be made for it.
func Of(name string) *Op {
	if o, ok := all.Load(name); ok {
		return o.(*Op)
	}
	o, _ := all.LoadOrStore(name, &Op{})
	return o.(*Op)
}

// Since counts one that began at t. Use it with defer.
func (o *Op) Since(t time.Time) {
	o.n.Add(1)
	o.ns.Add(int64(time.Since(t)))
}

// Table lists all of them, those that took longest in total first.
func Table() string {
	type row struct {
		name string
		n    int64
		t    time.Duration
	}
	var l []row
	all.Range(func(k, v any) bool {
		if o := v.(*Op); o.n.Load() > 0 {
			l = append(l, row{k.(string), o.n.Load(), time.Duration(o.ns.Load())})
		}
		return true
	})
	slices.SortFunc(l, func(a, b row) int { return int(b.t/1e3 - a.t/1e3) })
	var b strings.Builder
	for _, r := range l {
		fmt.Fprintf(&b, "%-22s %9d  %8.1f us each  %8.2f s\n", r.name, r.n, float64(r.t)/float64(r.n)/1e3, r.t.Seconds())
	}
	return b.String()
}

// Each calls fn with all that were done, by name.
func Each(fn func(name string, n int64, took time.Duration)) {
	all.Range(func(k, v any) bool {
		if o := v.(*Op); o.n.Load() > 0 {
			fn(k.(string), o.n.Load(), time.Duration(o.ns.Load()))
		}
		return true
	})
}

// Reset sets all of them to nothing.
func Reset() {
	all.Range(func(_, v any) bool {
		o := v.(*Op)
		o.n.Store(0)
		o.ns.Store(0)
		return true
	})
}
