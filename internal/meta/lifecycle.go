package meta

import (
	"bytes"
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// Rules by which a bucket's objects are deleted when their time has come: S3's
// lifecycle configuration.
//
// The active master goes through each bucket that has rules once a day, some at a
// time, with View.LifeNext, and has what is due deleted by the log. An entry of the
// log names what to look at and not what to delete: when it is applied each one is
// looked at again, by the rules, the files and the time that there are then. So it
// makes no difference what changes meanwhile, or if something is done twice.
//
// Days count from when a version was put, or if it has no id from the last change
// of the file, of any kind. They end at midnight UTC, as with S3. Snapshots are
// passed over, and so is what is locked.

const kLife = 'e' // bucket id8 -> Lifecycle

// Limits of the rules, the first and the last two of which are S3's.
const (
	MaxLifeRules = 1000
	maxLifeBytes = 256 << 10 // of all of a bucket's together
	MaxLifeDays  = 36500
	MaxLifeKeep  = 100
	maxLifeID    = 255
)

// LifeRule says what happens to objects, and to which. Of what it can do, at least
// one is set.
type LifeRule struct {
	ID  string `msgpack:"i,omitempty"`
	Off bool   `msgpack:"o,omitempty"`

	// Which ones: all these have to be so.
	Prefix string            `msgpack:"p,omitempty"`
	Tags   map[string]string `msgpack:"t,omitempty"`
	Min    uint64            `msgpack:"mi,omitempty"` // bytes, this many or more
	Max    uint64            `msgpack:"ma,omitempty"` // fewer than this many, 0 for any

	// Objects are deleted after so many days, or all from a day on. In a bucket
	// with versions that adds a delete marker.
	Days uint32 `msgpack:"d,omitempty"`
	Date int64  `msgpack:"da,omitempty"` // Unix ns, midnight UTC
	// Markers has delete markers go that have no version left under them. With Days
	// they do as well, once they are that old.
	Markers bool `msgpack:"m,omitempty"`
	// OldDays is after how many days older versions are deleted, but for the OldKeep
	// newest of each path.
	OldDays uint32 `msgpack:"od,omitempty"`
	OldKeep uint32 `msgpack:"ok,omitempty"`
	// Uploads is after how many days a multipart upload is given up.
	Uploads uint32 `msgpack:"u,omitempty"`
}

// Lifecycle is what is kept of it for a bucket.
type Lifecycle struct {
	Rules []LifeRule `msgpack:"r"`
	Since uint64     `msgpack:"s"`           // the log entry that set them
	Day   int64      `msgpack:"d,omitempty"` // the last for which all was gone through, since 1970
}

type (
	// SetLifecycle replaces all rules. With none the bucket has none.
	SetLifecycle struct {
		Bucket string     `msgpack:"b"`
		Rules  []LifeRule `msgpack:"r"`
	} // Bucket
	// LifeItem is something to look at: the object of a path, with At one of its
	// older versions or delete markers, or an upload.
	LifeItem struct {
		Path   string `msgpack:"p,omitempty"`
		At     uint64 `msgpack:"a,omitempty"`
		Upload string `msgpack:"u,omitempty"`
	}
	// Expire deletes those of the items whose time has come.
	Expire struct {
		Bucket string     `msgpack:"b"`
		Items  []LifeItem `msgpack:"i"`
	} // Expired
	Expired struct {
		Deleted int `msgpack:"d"`
	}
	// LifeDone notes that a day is done, unless the rules were changed since.
	LifeDone struct {
		Bucket string `msgpack:"b"`
		Since  uint64 `msgpack:"s"`
		Day    int64  `msgpack:"d"`
	}
	QLifecycle struct { // "lifecycle" -> Lifecycle
		Bucket string
	}
)

func lifeKey(bucket uint32) []byte { return key(kLife, be8(uint64(bucket))) }

// Valid says what is wrong with a rule.
func (r *LifeRule) Valid() *Error {
	uploads := r.Uploads > 0
	switch {
	case len(r.ID) > maxLifeID || !utf8.ValidString(r.ID):
		return errf(Invalid, "a rule's name can have %d characters", maxLifeID)
	case len(r.Prefix) > 1024 || !utf8.ValidString(r.Prefix):
		return errf(Invalid, "a prefix can have 1024 characters")
	case r.Days == 0 && r.Date == 0 && !r.Markers && r.OldDays == 0 && !uploads:
		return errf(Invalid, "a rule has to say what is deleted, and when")
	case r.Days > 0 && r.Date != 0 || r.Markers && (r.Days > 0 || r.Date != 0):
		return errf(Invalid, "a rule deletes objects after some days, or from a day on, or delete markers that are left over: one of these")
	case r.Days > MaxLifeDays || r.OldDays > MaxLifeDays || r.Uploads > MaxLifeDays:
		return errf(Invalid, "a rule can wait %d days at most", MaxLifeDays)
	case r.Date < 0 || r.Date%day != 0:
		return errf(Invalid, "a rule's date has to be midnight UTC")
	case r.OldKeep > 0 && r.OldDays == 0:
		return errf(Invalid, "a rule that keeps some of the older versions has to say after how many days the others go")
	case r.OldKeep > MaxLifeKeep:
		return errf(Invalid, "a rule can keep the %d newest of the older versions at most", MaxLifeKeep)
	case r.Max > 0 && r.Min >= r.Max:
		return errf(Invalid, "no object can be as large as a rule says")
	case (r.Markers || uploads) && (len(r.Tags) > 0 || r.Min > 0 || r.Max > 0):
		return errf(Invalid, "delete markers and uploads have no tags and no size that a rule could go by")
	}
	return ValidTags(r.Tags)
}

func validRules(l []LifeRule) *Error {
	if len(l) > MaxLifeRules {
		return errf(Invalid, "a bucket can have %d rules", MaxLifeRules)
	}
	ids := map[string]bool{}
	for n := range l {
		if err := l[n].Valid(); err != nil {
			return err
		}
		if l[n].ID != "" && ids[l[n].ID] {
			return errf(Invalid, "two rules are named %q", l[n].ID)
		}
		ids[l[n].ID] = true
	}
	return nil
}

func setLifecycle(t *tx, r *SetLifecycle) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	if err := validRules(r.Rules); err != nil {
		return nil, err
	}
	if len(r.Rules) == 0 {
		t.del(lifeKey(b.ID))
	} else {
		x := Encode(&Lifecycle{Rules: r.Rules, Since: t.index})
		if len(x) > maxLifeBytes {
			return nil, errf(TooBig, "the rules are too long: %d bytes, and %d is the most", len(x), maxLifeBytes)
		}
		t.put(lifeKey(b.ID), x)
	}
	b.LifeRules = len(r.Rules)
	t.in(b.ID)
	t.save(key(kBucket, []byte(b.Name)), b)
	(&View{t: t}).fill(b)
	return b, nil
}

// ---- what is due

// passed says whether so many days are over since a time, and the day in which
// they were.
func passed(since int64, days uint32, now int64) bool {
	end := since + int64(days)*day
	return now >= (end+day-1)/day*day
}

// born is from when an object's days count.
func (i *Inode) born() int64 {
	if i.Ver != 0 {
		return int64(i.Ver)
	}
	return i.Ctime
}

// takes says whether a rule is for a file, or with nil for a delete marker.
func (r *LifeRule) takes(path string, i *Inode) bool {
	if r.Off || !strings.HasPrefix(path, r.Prefix) {
		return false
	}
	if i == nil {
		return len(r.Tags) == 0 && r.Min == 0 && r.Max == 0
	}
	if i.Size < r.Min || r.Max > 0 && i.Size >= r.Max {
		return false
	}
	for k, v := range r.Tags { // any order: all have to be there
		if x, ok := i.Tags[k]; !ok || x != v {
			return false
		}
	}
	return true
}

// object says whether the time of an object has come.
func (l *Lifecycle) object(path string, i *Inode, now int64) bool {
	return slices.ContainsFunc(l.Rules, func(r LifeRule) bool {
		return r.takes(path, i) && (r.Days > 0 && passed(i.born(), r.Days, now) || r.Date > 0 && now >= r.Date)
	})
}

// marker says whether that of a delete marker has that is all there is of a path.
func (l *Lifecycle) marker(path string, v *Version, now int64) bool {
	return slices.ContainsFunc(l.Rules, func(r LifeRule) bool {
		return r.takes(path, nil) && (r.Markers || r.Days > 0 && passed(v.At, r.Days, now))
	})
}

// older says whether that of an older version has, or that of a marker that isn't
// the newest. Newer is how many older versions are newer than it, without markers:
// OldKeep is for having something to go back to.
func (l *Lifecycle) older(path string, v *Version, i *Inode, newer int, now int64) bool {
	return slices.ContainsFunc(l.Rules, func(r LifeRule) bool {
		return r.OldDays > 0 && r.takes(path, i) && newer >= int(r.OldKeep) && passed(v.At, r.OldDays, now)
	})
}

func (l *Lifecycle) upload(u *Upload, now int64) bool {
	return slices.ContainsFunc(l.Rules, func(r LifeRule) bool {
		return r.Uploads > 0 && r.takes(u.Path, nil) && passed(u.At, r.Uploads, now)
	})
}

// ---- deleting it

func expire(t *tx, r *Expire) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	out := &Expired{}
	l, ok := load[Lifecycle](t, lifeKey(b.ID))
	if !ok {
		return out, nil
	}
	for _, x := range r.Items {
		var done bool
		switch {
		case x.Upload != "":
			u, ok := load[Upload](t, key(kUpload, []byte(x.Upload)))
			if done = ok && u.Bucket == b.ID && l.upload(u, t.now); done {
				t.endUpload(x.Upload)
			}
		case x.At != 0:
			done = t.expireVersion(b, l, x.Path, x.At)
		default:
			var err *Error
			if done, err = t.expireObject(b, l, x.Path); err != nil {
				return nil, err
			}
		}
		if done {
			out.Deleted++
		}
	}
	return out, nil
}

func (t *tx) expireObject(b *Bucket, l *Lifecycle, path string) (bool, *Error) {
	names, isDir, err := SplitPath(path)
	if err != nil || isDir {
		return false, nil
	}
	_, i := t.walk(b, names)
	if i == nil || i.Kind != File || i.Snap != 0 {
		return false, nil
	}
	if !l.object(path, i, t.now) || i.Lock.held(t.now) {
		return false, nil
	}
	// One that is written to by way of a journal looks older than it is. With that
	// taken in it is looked at again.
	t.free(i.Ino)
	_, err = removeObject(t, &RemoveObject{Bucket: b.Name, Path: path})
	return err == nil, err
}

func (t *tx) expireVersion(b *Bucket, l *Lifecycle, path string, at uint64) bool {
	v, ok := load[Version](t, versionKey(b.ID, path, at))
	if !ok {
		return false
	}
	i := t.fileOf(v)
	if i != nil && i.Lock.held(t.now) {
		return false
	}
	if i == nil && t.newestMarker(b, path, at) {
		if _, under := t.older(b.ID, path, at-1); under != nil || !l.marker(path, v, t.now) {
			return false
		}
	} else {
		if !l.older(path, v, i, t.newerThan(b, path, at, l.keeps()), t.now) {
			return false
		}
	}
	t.dropVersion(b, path, at, v, i)
	return true
}

// keeps is how many older versions any of the rules keeps at most.
func (l *Lifecycle) keeps() (n uint32) {
	for _, r := range l.Rules {
		n = max(n, r.OldKeep)
	}
	return n
}

// newerThan counts older versions that are newer than one, without markers, up to
// a number.
func (t *tx) newerThan(b *Bucket, path string, at uint64, most uint32) (n int) {
	if most == 0 {
		return 0
	}
	t.scanStored(versionsKey(b.ID, path), nil, true, func(k, x []byte) bool {
		if _, is := ofVersion(k); is <= at {
			return false
		}
		if y, ok := t.dirty[string(k)]; ok && y == nil { // this entry deleted it; it adds none here
			return true
		}
		if unpack[Version](x).Ino != 0 {
			n++
		}
		return n < int(most)
	})
	return n
}

// newestMarker says whether the version there, which is a delete marker, is what
// counts of a path: S3 clients are told then that there is no object.
func (t *tx) newestMarker(b *Bucket, path string, at uint64) bool {
	if n, _ := t.newest(b.ID, path); n != at {
		return false
	}
	_, i := t.walkTo(b, path)
	return i == nil || i.Kind != File
}

func lifeDone(t *tx, r *LifeDone) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	if l, ok := load[Lifecycle](t, lifeKey(b.ID)); ok && l.Since == r.Since {
		l.Day = r.Day
		t.save(lifeKey(b.ID), l)
	}
	return nil, nil
}

// ---- finding it

func (v *View) Lifecycle(bucket string) (*Lifecycle, error) {
	b, ok := v.t.bucket(bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", bucket)
	}
	if b.LifeRules > 0 {
		if l, ok := load[Lifecycle](v.t, lifeKey(b.ID)); ok {
			return l, nil
		}
	}
	return &Lifecycle{}, nil
}

// LifeWalk goes through a bucket for a day.
type LifeWalk struct {
	Bucket string
	Day    int64
	l      *Lifecycle
	part   int    // 0 for objects, then older versions, then uploads
	n      int    // which of the prefixes to look under
	after  []byte // a path, or a version's key
	same   string // a path of which there are more versions to come
}

const (
	lifeLooks = 2000 // how many objects or versions one LifeNext looks at, about

	// MaxExpire is how many items one Expire should have.
	MaxExpire = 100
)

// lifeItems is how many LifeNext finds at most.
var lifeItems = 10000

// LifeToday lists what is to be gone through. Now is the log's time.
func (v *View) LifeToday(now int64) (list []*LifeWalk) {
	for _, b := range all[Bucket](v, kBucket) {
		if b.LifeRules == 0 {
			continue
		}
		if l, ok := load[Lifecycle](v.t, lifeKey(b.ID)); ok && l.Day < now/day {
			list = append(list, &LifeWalk{Bucket: b.Name, Day: now / day, l: l})
		}
	}
	return list
}

// Done is what to note when all was gone through.
func (w *LifeWalk) Done() *LifeDone { return &LifeDone{w.Bucket, w.l.Since, w.Day} }

// prefixes are those of the rules that something is so of, without those that are
// within others.
func (l *Lifecycle) prefixes(want func(r *LifeRule) bool) (out []string) {
	var all []string
	for n := range l.Rules {
		if r := &l.Rules[n]; !r.Off && want(r) {
			all = append(all, r.Prefix)
		}
	}
	slices.Sort(all)
	for _, p := range all {
		if len(out) == 0 || !strings.HasPrefix(p, out[len(out)-1]) {
			out = append(out, p)
		}
	}
	return out
}

// LifeNext finds what is due among the next ones. After those are deleted it is to
// be called with how many were. More is false once all was looked at, or if the
// rules were changed: then there is a new walk to be made.
//
// A folder that is still to be filled is refused with Unfilled, like for all who
// look into it. It is to be called again then, and goes on from the same place.
func (v *View) LifeNext(w *LifeWalk, now int64, deleted int) (items []LifeItem, more bool, err error) {
	at := *w
	if items, more, err = v.lifeNext(&at, now, deleted); err == nil {
		*w = at
	}
	return items, more, err
}

func (v *View) lifeNext(w *LifeWalk, now int64, deleted int) (items []LifeItem, more bool, err error) {
	l, err := v.Lifecycle(w.Bucket)
	if err != nil {
		return nil, false, err
	}
	b, _ := v.t.bucket(w.Bucket)
	if l.Since != w.l.Since {
		return nil, false, errf(Changed, "the rules of bucket %s", w.Bucket)
	}
	if w.same != "" && deleted == 0 { // nothing came of those, so the others are passed over
		w.after = after(versionsKey(b.ID, w.same))
	}
	w.same = ""
	switch w.part {
	case 0:
		p := l.prefixes(func(r *LifeRule) bool { return r.Days > 0 || r.Date > 0 })
		if w.n >= len(p) {
			break
		}
		page, err := v.list(w.Bucket, p[w.n], "", string(w.after), lifeLooks, nil)
		if err != nil {
			return nil, false, err
		}
		for _, o := range page.Objects {
			if i := o.inode; i != nil && i.Kind == File && i.Snap == 0 && l.object(o.Path, i, now) && !i.Lock.held(now) {
				items = append(items, LifeItem{Path: o.Path})
			}
		}
		if w.after = []byte(page.Next); page.Next == "" {
			w.n++
		}
		return items, true, nil
	case 1:
		if b.Versioning == Unversioned {
			break
		}
		p := l.prefixes(func(r *LifeRule) bool { return r.OldDays > 0 || r.Markers || r.Days > 0 })
		if w.n >= len(p) {
			break
		}
		items = v.lifeVersions(w, b, l, p[w.n], now)
		if w.after == nil {
			w.n++
		}
		return items, true, nil
	default:
		if len(l.prefixes(func(r *LifeRule) bool { return r.Uploads > 0 })) > 0 {
			for _, u := range v.Uploads(b.ID) {
				if l.upload(u, now) {
					items = append(items, LifeItem{Upload: u.ID})
				}
			}
		}
		return items, false, nil
	}
	w.part, w.n, w.after = w.part+1, 0, nil
	return nil, true, nil
}

// lifeVersions looks at the older versions from w.after on, path by path.
func (v *View) lifeVersions(w *LifeWalk, b *Bucket, l *Lifecycle, prefix string, now int64) (items []LifeItem) {
	type one struct {
		at uint64
		v  *Version
	}
	var (
		path   string
		group  []one
		looked int
	)
	stop := false
	finish := func() {
		newer, before := 0, len(items)
		for n, x := range group {
			i := v.t.fileOf(x.v)
			var is bool
			if i == nil && n == 0 && v.t.newestMarker(b, path, x.at) {
				is = len(group) == 1 && l.marker(path, x.v, now)
			} else {
				is = l.older(path, x.v, i, newer, now) && (i == nil || !i.Lock.held(now))
			}
			if is {
				items = append(items, LifeItem{Path: path, At: x.at})
			}
			if i != nil {
				newer++
			}
		}
		slices.Reverse(items[before:]) // the oldest first, so that the others stay what they are
		if len(items) > lifeItems {
			stop, w.after = true, versionsKey(b.ID, path)
			if before > 0 {
				items = items[:before] // this path is for the next time
			} else {
				items, w.same = items[:lifeItems], path
			}
		}
		group = nil
	}
	all := append(key(kVersion, be8(uint64(b.ID))), prefix...)
	start := cmp.Or(string(w.after), string(all))
	w.after = nil
	v.t.scanStored(all, []byte(start), true, func(k, x []byte) bool {
		p, at := ofVersion(k)
		if p != path || len(group) == 0 {
			if finish(); stop {
				return false
			}
			if looked >= lifeLooks {
				w.after = bytes.Clone(k)
				return false
			}
			path = p
		}
		looked++
		group = append(group, one{at, unpack[Version](x)})
		return true
	})
	finish()
	return items
}

// checkLifecycle looks whether buckets and their rules fit.
func (v *View) checkLifecycle(bad func(*Error)) {
	has := map[uint32]int{}
	v.t.scan(key(kLife), nil, true, func(k, x []byte) bool {
		has[uint32(be8u(k[1:]))] = len(unpack[Lifecycle](x).Rules)
		return true
	})
	for _, b := range all[Bucket](v, kBucket) {
		if has[b.ID] != b.LifeRules {
			bad(errf(Internal, "bucket %s says it has %d lifecycle rules, and has %d", b.Name, b.LifeRules, has[b.ID]))
		}
		delete(has, b.ID)
	}
	for _, id := range slices.Sorted(maps.Keys(has)) {
		bad(errf(Internal, "there are lifecycle rules of bucket %d, which is missing", id))
	}
}
