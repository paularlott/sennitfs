package meta

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Where the copies of a bucket's chunks belong is said by groups: so many
// copies on disks with these tags. A tag is any word given to a server or one
// of its disks; nothing here knows what it means. Copies are on different
// machines, or on different disks where there are too few machines to choose
// from. Being on enough machines comes first: a copy at the wrong place is one
// that counts, and is moved when there is room at the right one.

// Group is N copies on disks that have all tags of one of Any, or on any disk.
type Group struct {
	N   int        `msgpack:"n"`
	Any [][]string `msgpack:"a,omitempty"`
}

// MostCopies is the most copies a chunk can have.
const MostCopies = 9

// ValidTag says whether a word can be a tag. What rules are written with can't
// be in it.
func ValidTag(s string) bool {
	return s != "" && len(s) <= 63 && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("=._:-", r))
	})
}

// ParseGroups reads "3", "3 ssd", "2 dc=mel+ssd, 1 dc=syd/dc=per": a comma
// begins another group, + is and, / is or, and + binds first.
func ParseGroups(s string) (l []Group, err error) {
	n := 0
	for _, part := range strings.Split(s, ",") {
		f := strings.Fields(part)
		if len(f) == 0 || len(f) > 2 {
			return nil, fmt.Errorf("%q: it has to be like \"3\", \"3 ssd\" or \"2 dc=mel+ssd, 1 dc=syd\"", strings.TrimSpace(part))
		}
		g := Group{}
		if g.N, err = strconv.Atoi(f[0]); err != nil || g.N < 1 {
			return nil, fmt.Errorf("%q has to begin with the number of copies", strings.TrimSpace(part))
		}
		if len(f) == 2 {
			for _, a := range strings.Split(f[1], "/") {
				tags := strings.Split(a, "+")
				for _, t := range tags {
					if !ValidTag(t) {
						return nil, fmt.Errorf("%q can't be a tag: letters, digits and = . _ : - are allowed", t)
					}
				}
				g.Any = append(g.Any, tags)
			}
		}
		n += g.N
		l = append(l, g)
	}
	if n > MostCopies {
		return nil, fmt.Errorf("%d copies are too many, %d is the most", n, MostCopies)
	}
	return l, nil
}

func (g Group) String() string {
	s := strconv.Itoa(g.N)
	for i, a := range g.Any {
		s += map[bool]string{true: " ", false: "/"}[i == 0] + strings.Join(a, "+")
	}
	return s
}

// ShowGroups writes groups as ParseGroups reads them.
func ShowGroups(l []Group) string {
	var s []string
	for _, g := range l {
		s = append(s, g.String())
	}
	return strings.Join(s, ", ")
}

// Total is how many copies groups ask for.
func Total(l []Group) (n int) {
	for _, g := range l {
		n += g.N
	}
	return n
}

// First are the groups for the first n copies.
func First(l []Group, n int) (out []Group) {
	for _, g := range l {
		if g.N = min(g.N, n); g.N > 0 {
			out = append(out, g)
			n -= g.N
		}
	}
	return out
}

// Idling is what becomes of chunks that nobody has read for long.
type Idling struct {
	Groups []Group `msgpack:"g"` // where their copies belong then
	After  int64   `msgpack:"a"` // not read for this long, in nanoseconds
	// Read this often within that time, a chunk goes back.
	Reads  int   `msgpack:"r"`
	Within int64 `msgpack:"w"`
}

// The values where none are given.
const (
	IdleAfter  = 7 * 24 * time.Hour
	WakeReads  = 2
	WakeWithin = 15 * time.Minute
)

// place sets where a bucket's copies belong, as far as something is given.
func (t *tx) place(b *Bucket, copies int, groups []Group, idle *Idling) *Error {
	if len(groups) > 0 {
		if err := cmp.Or(validGroups(groups), t.known(groups)); err != nil {
			return err
		}
		b.Copies, b.Groups = Total(groups), groups
	} else if copies != 0 {
		if copies < 0 || copies > MostCopies {
			return errf(Invalid, "%d copies", copies)
		}
		b.Copies, b.Groups = copies, nil
	}
	if idle != nil && len(idle.Groups) == 0 {
		b.Idle = nil
	} else if idle != nil {
		if err := cmp.Or(validGroups(idle.Groups), t.known(idle.Groups)); err != nil {
			return err
		}
		x := *idle
		x.After, x.Within, x.Reads = cmp.Or(x.After, int64(IdleAfter)), cmp.Or(x.Within, int64(WakeWithin)), cmp.Or(x.Reads, WakeReads)
		if x.After < int64(time.Second) || x.Within < 0 || x.Reads < 1 || x.Reads > 1000 {
			return errf(Invalid, "when chunks are idle: after %s, back with %d reads within %s", time.Duration(x.After), x.Reads, time.Duration(x.Within))
		}
		b.Idle = &x
	}
	if b.Idle != nil && Total(b.Idle.Groups) < b.Writes() {
		return errf(Invalid, "%d copies of idle chunks are fewer than the %d that a write waits for", Total(b.Idle.Groups), b.Writes())
	}
	return nil
}

// ParseCopies reads a rule, and gives only the number if any disks will do.
func ParseCopies(s string) (copies int, groups []Group, err error) {
	l, err := ParseGroups(s)
	if err != nil {
		return 0, nil, err
	}
	if !slices.ContainsFunc(l, func(g Group) bool { return len(g.Any) > 0 }) {
		return Total(l), nil, nil
	}
	return Total(l), l, nil
}

// Copying is the bucket's rule, as it is written.
func (b *Bucket) Copying() string { return ShowGroups(b.Rule(false)) }

func validGroups(l []Group) *Error {
	for _, g := range l {
		if g.N < 1 {
			return errf(Invalid, "a group of %d copies", g.N)
		}
		for _, a := range g.Any {
			if len(a) == 0 || slices.ContainsFunc(a, func(t string) bool { return !ValidTag(t) }) {
				return errf(Invalid, "tags %q", a)
			}
		}
	}
	if n := Total(l); n < 1 || n > MostCopies {
		return errf(Invalid, "%d copies", n)
	}
	return nil
}

// Takes says whether a copy of this group may be on a disk with these tags.
func (g Group) Takes(tags []string) bool {
	return len(g.Any) == 0 || slices.ContainsFunc(g.Any, func(all []string) bool {
		return !slices.ContainsFunc(all, func(t string) bool { return !slices.Contains(tags, t) })
	})
}

// TagsOf are the tags of a disk, those of its server included.
func (s *Server) TagsOf(disk string) []string {
	if l := s.DiskTags[disk]; len(l) > 0 {
		return append(s.Tags[:len(s.Tags):len(s.Tags)], l...)
	}
	return s.Tags
}

// Spot is a disk that has a copy, or could have one.
type Spot struct {
	Server, Disk, Machine string
	Tags                  []string
}

// Demand is what one bucket asks of a chunk.
type Demand struct {
	Groups []Group
	// Spread is how many different machines the copies can be on at all. If
	// that is fewer than there are to be copies, others go on more disks of the
	// same machines.
	Spread int
}

// Fitted says which spot each copy that is wanted is on, by its index, or -1.
type Fitted struct {
	Slots []Group // one for each copy, with N 1
	Right []int   // as the group asks for
	// Other is one elsewhere that stands in until there is one at the right
	// place.
	Other []int
}

// Missing says whether there are too few copies.
func (f *Fitted) Missing() int {
	return f.count(func(i int) bool { return f.Right[i] < 0 && f.Other[i] < 0 })
}

// Wrong is how many copies are at another place than they belong.
func (f *Fitted) Wrong() int {
	return f.count(func(i int) bool { return f.Right[i] < 0 && f.Other[i] >= 0 })
}

func (f *Fitted) count(is func(int) bool) (n int) {
	for i := range f.Slots {
		if is(i) {
			n++
		}
	}
	return n
}

type diskOf struct{ server, disk string }

// Fit matches copies on spots with what is wanted. Spots that come first are
// used first where there is a choice.
func (w Demand) Fit(spots []Spot) *Fitted {
	f := &Fitted{}
	for _, g := range w.Groups {
		for range g.N {
			f.Slots = append(f.Slots, Group{N: 1, Any: g.Any})
			f.Right, f.Other = append(f.Right, -1), append(f.Other, -1)
		}
	}
	owner := map[string]int{} // of each machine in use, the slot
	upTo := 0                 // spots looked at
	var try func(slot int, seen map[string]bool) bool
	try = func(slot int, seen map[string]bool) bool {
		for i, s := range spots[:upTo] {
			if seen[s.Machine] || !f.Slots[slot].Takes(s.Tags) {
				continue
			}
			seen[s.Machine] = true
			if o, taken := owner[s.Machine]; !taken || try(o, seen) {
				owner[s.Machine], f.Right[slot] = slot, i
				return true
			}
		}
		return false
	}
	// One spot more at a time, so that a later one is used only if it helps.
	for left := len(f.Slots); upTo < len(spots) && left > 0; {
		upTo++
		for slot := range f.Slots {
			if f.Right[slot] < 0 && try(slot, map[string]bool{}) {
				left--
				break
			}
		}
	}
	disks := map[diskOf]bool{}
	for _, i := range f.Right {
		if i >= 0 {
			disks[diskOf{spots[i].Server, spots[i].Disk}] = true
		}
	}
	again := max(len(f.Slots)-w.Spread, 0) // copies that may share a machine
	fill := func(to []int, right, share bool) {
		for slot := range f.Slots {
			if f.Right[slot] >= 0 || f.Other[slot] >= 0 || share && again == 0 {
				continue
			}
			for i, s := range spots {
				d := diskOf{s.Server, s.Disk}
				_, taken := owner[s.Machine]
				if disks[d] || taken != share || right && !f.Slots[slot].Takes(s.Tags) {
					continue
				}
				if disks[d], to[slot] = true, i; share {
					again--
				} else {
					owner[s.Machine] = slot
				}
				break
			}
		}
	}
	fill(f.Right, true, true)
	fill(f.Other, false, false)
	fill(f.Other, false, true)
	return f
}

// spread is on how many different machines, of those with chunk servers, copies
// in these groups can be. One that is down counts: its copies are to come back,
// or be made on others, and not to be put together.
func spread(groups []Group, servers []*Server) int {
	machines := map[string]bool{}
	tagged := false
	for _, g := range groups {
		tagged = tagged || len(g.Any) > 0
	}
	var spots []Spot
	for _, s := range servers {
		machines[s.Machine] = true
		if tagged {
			for _, d := range s.Disks {
				spots = append(spots, Spot{s.ID, d.ID, s.Machine, s.TagsOf(d.ID)})
			}
		}
	}
	n := Total(groups)
	if !tagged {
		return min(n, len(machines))
	}
	f := Demand{Groups: groups, Spread: n}.Fit(spots)
	right := n - f.Missing() - f.Wrong()
	// Those left share the right machines as far as there are disks for it, and
	// others are elsewhere.
	f = Demand{Groups: groups, Spread: right}.Fit(spots)
	clear(machines)
	for i := range f.Slots {
		if at := max(f.Right[i], f.Other[i]); at >= 0 {
			machines[spots[at].Machine] = true
		}
	}
	return max(len(machines), 1)
}

// Rule is the groups a bucket asks for, for a chunk that is in use or for one
// that hasn't been read for long.
func (b *Bucket) Rule(idle bool) []Group {
	switch {
	case idle && b.Idle != nil:
		return b.Idle.Groups
	case len(b.Groups) > 0:
		return b.Groups
	}
	return []Group{{N: b.Copies}}
}

// wantOf is what a bucket asks for.
func (t *tx) wantOf(b *Bucket, idle bool) Demand {
	k := wantKey{b.ID, idle && b.Idle != nil}
	if w, ok := t.wants[k]; ok {
		return w
	}
	w := Demand{Groups: b.Rule(idle)}
	w.Spread = spread(w.Groups, (&View{t: t}).Servers())
	if t.wants == nil {
		t.wants = map[wantKey]Demand{}
	}
	t.wants[k] = w
	return w
}

type wantKey struct {
	bucket uint32
	idle   bool
}

// wanted is what all buckets that use a chunk ask for.
func (t *tx) wanted(c *Chunk) (l []Demand) {
	var in []*Bucket
	idle := c.Idle
	for _, u := range c.Uses {
		b, ok := t.asking(u.Bucket)
		if !ok {
			b = &Bucket{ID: u.Bucket, Copies: 1} // deleted, not purged yet
		} else if b.Idle == nil {
			idle = false // in one that keeps all in the same place
		}
		in = append(in, b)
	}
	for _, b := range in {
		l = append(l, t.wantOf(b, idle))
	}
	return l
}

// enough says whether copies are on as many disks as are wanted, and those on as
// many machines as there can be. Where they belong is another matter.
func (t *tx) enough(copies []Copy, n int, spread func() int) bool {
	machines := t.machines(copies)
	if machines >= n {
		return true
	}
	var disks []diskOf
	for _, c := range copies {
		if d := (diskOf{c.Server, c.Disk}); t.machine(c.Server) != "" && !slices.Contains(disks, d) {
			disks = append(disks, d)
		}
	}
	return len(disks) >= n && machines >= min(n, spread())
}

// enoughFor is enough for all buckets that use a chunk.
func (t *tx) enoughFor(copies []Copy, c *Chunk) bool {
	return len(copies) > 0 && !slices.ContainsFunc(t.wanted(c), func(w Demand) bool {
		return !t.enough(copies, Total(w.Groups), func() int { return w.Spread })
	})
}

// shares says whether copies of a chunk may be on several disks of one machine.
func (t *tx) shares(c *Chunk, of *Bucket) bool {
	more := func(w Demand) bool { return w.Spread < Total(w.Groups) }
	return of != nil && more(t.wantOf(of, c.Idle)) || slices.ContainsFunc(t.wanted(c), more)
}

// Plain says whether copies may be on any disks, on as many machines as there
// are to be copies.
func (w Demand) Plain() bool {
	return w.Spread >= Total(w.Groups) && !slices.ContainsFunc(w.Groups, func(g Group) bool { return len(g.Any) > 0 })
}

// Wants is what the buckets that use a chunk ask for.
func (v *View) Wants(c *Chunk) []Demand { return v.t.wanted(c) }

// Enough says whether copies are enough for all buckets that use a chunk.
func (v *View) Enough(copies []Copy, c *Chunk) bool { return v.t.enoughFor(copies, c) }

// EnoughNow says whether copies are as many as a write to a bucket waits for.
func (v *View) EnoughNow(copies []Copy, b *Bucket) bool {
	return v.t.enough(copies, b.Writes(), func() int { return v.t.wantOf(b, false).Spread })
}

// WantOf is what a bucket asks for new chunks.
func (v *View) WantOf(b *Bucket) Demand { return v.t.wantOf(b, false) }

// Tags are all that disks have, in order.
func (v *View) Tags() (l []string) {
	for _, s := range v.Servers() {
		for _, d := range s.Disks {
			l = append(l, s.TagsOf(d.ID)...)
		}
	}
	slices.Sort(l)
	return slices.Compact(l)
}

// known refuses tags that no disk has, which are most likely misspelled.
func (t *tx) known(l []Group) *Error {
	have := (&View{t: t}).Tags()
	for _, g := range l {
		for _, a := range g.Any {
			for _, x := range a {
				if !slices.Contains(have, x) {
					if len(have) == 0 {
						return errf(Invalid, "no disk has the tag %s, nor any other: give some with \"sennit server tag\"", x)
					}
					return errf(Invalid, "no disk has the tag %s. There are: %s", x, strings.Join(have, ", "))
				}
			}
		}
	}
	return nil
}

func tagServer(t *tx, r *TagServer) (any, *Error) {
	k := key(kServer, []byte(r.ID))
	s, ok := load[Server](t, k)
	if !ok {
		return nil, errf(NoEntry, "server %s", r.ID)
	}
	for _, x := range r.Add {
		if !ValidTag(x) {
			return nil, errf(Invalid, "%q can't be a tag: letters, digits and = . _ : - are allowed", x)
		}
	}
	change := func(l []string) []string {
		l = append(slices.DeleteFunc(slices.Clone(l), func(x string) bool { return slices.Contains(r.Remove, x) }), r.Add...)
		slices.Sort(l)
		return slices.Compact(l)
	}
	if r.Disk == "" {
		s.Tags = change(s.Tags)
	} else {
		at := slices.IndexFunc(s.Disks, func(d Disk) bool { return d.ID == r.Disk || d.Path == r.Disk })
		if at < 0 {
			return nil, errf(NoEntry, "disk %s on %s", r.Disk, r.ID)
		}
		id := s.Disks[at].ID
		l := change(s.DiskTags[id])
		if delete(s.DiskTags, id); len(l) > 0 {
			if s.DiskTags == nil {
				s.DiskTags = map[string][]string{}
			}
			s.DiskTags[id] = l
		}
	}
	t.save(k, s)
	return nil, nil
}
