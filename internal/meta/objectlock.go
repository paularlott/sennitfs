package meta

import (
	"maps"
	"unicode/utf8"
)

// In a bucket made for it, a version of an object can be locked: until a time, or
// as long as somebody holds it. Until then nothing deletes or changes it, whoever
// asks and by whatever way. That is seen to here, where every change ends up, and
// not by those who ask:
//
//   - Every file that is deleted goes through removed, and every change of content
//     through resize. Both refuse a locked one. What changes its attributes, or
//     takes its name away, asks retained.
//   - An S3 client may put another object in its place, or a delete marker. It
//     stays then as an older version.
//   - A folder that has something in it can't get another name in such a bucket, as
//     what is in it would have other paths then.
//
// Time is the log's own: that of the active master when it added the entry, and
// never less than before. No client's clock plays a part.

// How a version is retained.
const (
	Governance uint8 = iota + 1 // who looks after the cluster can end it
	Compliance                  // nobody can, or make it shorter
)

// Retention is until when a version is kept, and how. Both are 0 for not at all.
type Retention struct {
	Mode  uint8 `msgpack:"m,omitempty"`
	Until int64 `msgpack:"u,omitempty"` // Unix ns
}

// ObjectLock is on one version.
type ObjectLock struct {
	Retention `msgpack:",inline"`
	Hold      bool `msgpack:"h,omitempty"`
}

// LockRule is what a bucket has new objects get, if they don't say: nothing
// without a Mode, else either Days or Years.
type LockRule struct {
	Mode  uint8  `msgpack:"m,omitempty"`
	Days  uint32 `msgpack:"d,omitempty"`
	Years uint32 `msgpack:"y,omitempty"`
}

// MaxLockDays is the longest that a rule can say, as with S3, and MaxLockYears.
const (
	MaxLockDays  = 36500
	MaxLockYears = 100
)

const day = int64(24 * 60 * 60 * 1e9)

func (l *LockRule) until(now int64) int64 {
	return now + (int64(l.Days)+int64(l.Years)*365)*day
}

// held says whether nobody may change or delete what has this lock.
func (l *ObjectLock) held(now int64) bool {
	return l != nil && (l.Hold || l.Mode != 0 && l.Until > now)
}

// Held is held, for who wants to say so before asking the masters. They decide.
func (i *Inode) Held(now int64) bool { return i.Lock.held(now) }

// retained refuses to change or delete a file that is locked.
func (t *tx) retained(i *Inode) *Error {
	if !i.Lock.held(t.now) {
		return nil
	}
	e := errf(Retained, "%q is locked and can't be changed or deleted yet", i.Name)
	e.Ino = i.Ino
	return e
}

// retained is the same passed up by panic, where a change is already under way.
type retained struct{ err *Error }

func (r retained) refusal() *Error { return r.err }

// unlock ends a lock before its file is deleted, if that may be.
func (t *tx) unlock(i *Inode, bypass bool) *Error {
	if bypass && i.Lock.held(t.now) && !i.Lock.Hold && i.Lock.Mode == Governance {
		i.Lock = nil
	}
	return t.retained(i)
}

// mayMove says whether something can get another name.
func (t *tx) mayMove(i *Inode) *Error {
	if i.Kind != Dir {
		return t.retained(i)
	}
	if b, ok := t.bucketByID(i.Bucket); ok && b.Lock != nil && !t.emptyDir(i.Ino) {
		return errf(Retained, "in bucket %s objects can be locked, and a folder with something in it can't be moved there", b.Name)
	}
	return nil
}

func (r *Retention) valid(now int64) *Error {
	switch {
	case r.Mode == 0 && r.Until == 0:
	case r.Mode != Governance && r.Mode != Compliance:
		return errf(Invalid, "a lock has to be in governance or compliance mode")
	case r.Until <= now:
		return errf(Invalid, "a lock has to be until a time that is still to come")
	}
	return nil
}

// lockFor is the lock of a new object: what was asked for, or the bucket's rule.
func (t *tx) lockFor(b *Bucket, asked *ObjectLock) (*ObjectLock, *Error) {
	var l ObjectLock
	if asked != nil {
		l = *asked
	}
	if asked != nil && b.Lock == nil {
		return nil, errf(Invalid, "bucket %s was not made for locking objects", b.Name)
	}
	if err := l.valid(t.now); err != nil {
		return nil, err
	}
	if l.Mode == 0 && b.Lock != nil && b.Lock.Mode != 0 {
		l.Retention = Retention{b.Lock.Mode, b.Lock.until(t.now)}
	}
	if l == (ObjectLock{}) {
		return nil, nil
	}
	return &l, nil
}

// retain changes until when a version is kept.
func (t *tx) retain(l *ObjectLock, r Retention, bypass bool) *Error {
	if err := r.valid(t.now); err != nil {
		return err
	}
	if l.Mode != 0 && l.Until > t.now {
		weaker := r.Mode < l.Mode || r.Until < l.Until
		if weaker && l.Mode == Compliance {
			return errf(Retained, "a lock in compliance mode can only be made longer")
		}
		if weaker && !bypass {
			return errf(Retained, "a lock in governance mode can only be made longer, unless that is bypassed")
		}
	}
	l.Retention = r
	return nil
}

// Limits of tags, which are S3's.
const (
	MaxTags     = 10
	maxTagKey   = 128
	maxTagValue = 256
)

// ValidTags says what is wrong with tags.
func ValidTags(m map[string]string) *Error {
	if len(m) > MaxTags {
		return errf(Invalid, "an object can have %d tags at most", MaxTags)
	}
	for k, v := range m { // any order: it is the same error for all
		if k == "" || utf8.RuneCountInString(k) > maxTagKey || utf8.RuneCountInString(v) > maxTagValue || !utf8.ValidString(k) || !utf8.ValidString(v) {
			return errf(Invalid, "a tag's key has to have 1 to %d characters, and its value %d at most", maxTagKey, maxTagValue)
		}
	}
	return nil
}

func markObject(t *tx, r *MarkObject) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	by, err := b.For(r.By)
	if err != nil {
		return nil, err
	}
	if r.Version != "" && !ValidVersion(r.Version) {
		return nil, errf(Invalid, "version id %q", r.Version)
	}
	f, err := t.version(b, r.Path, r.Version)
	if err != nil {
		return nil, err
	}
	if f == nil || f.i == nil || r.Version == "" && f.v != nil {
		return nil, errf(NoEntry, "%s", r.Path)
	}
	i := f.i
	t.guard(i)
	t.free(i.Ino)
	if !f.may(by, 0) || !by.May(i, MayWrite) {
		return nil, errf(Denied, "%s", r.Path)
	}
	if r.SetTags {
		if err := ValidTags(r.Tags); err != nil {
			return nil, err
		}
		i.Tags = maps.Clone(r.Tags)
	}
	if r.Retain != nil || r.Hold != nil {
		switch {
		case b.Lock == nil:
			return nil, errf(Invalid, "bucket %s was not made for locking objects", b.Name)
		case i.Kind != File || i.Links != 0:
			return nil, errf(Invalid, "only a file with one name can be locked")
		}
		l := ObjectLock{}
		if i.Lock != nil {
			l = *i.Lock
		}
		if r.Hold != nil {
			l.Hold = *r.Hold
		}
		if r.Retain != nil {
			if err := t.retain(&l, *r.Retain, r.Bypass); err != nil {
				return nil, err
			}
		}
		if i.Lock = &l; l == (ObjectLock{}) {
			i.Lock = nil
		}
	}
	if i.Kind == File {
		i.ETag = i.Tag() // which would change with it
	}
	at := i.Ctime
	t.changed(i)
	i.Ctime = at // the days of lifecycle rules go on, and no mount sees tags or locks
	t.saveInode(i)
	return &Gone{Version: f.id}, nil
}

// setObjects changes what a bucket does with objects.
func setObjects(t *tx, r *SetObjects) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	if v := r.Versioning; v != nil {
		switch {
		case *v != Versioned && *v != Suspended:
			return nil, errf(Invalid, "versioning can be on or suspended")
		case *v == Suspended && b.Versioning == Unversioned:
			return nil, errf(Invalid, "bucket %s keeps no versions that could be suspended", b.Name)
		case *v == Suspended && b.Lock != nil:
			return nil, errf(Retained, "objects in bucket %s can be locked, so versioning can't be suspended", b.Name)
		}
		b.Versioning = *v
	}
	if l := r.Lock; l != nil {
		switch {
		case b.Versioning != Versioned:
			return nil, errf(Invalid, "bucket %s has to keep versions before objects can be locked", b.Name)
		case l.Mode > Compliance || (l.Mode != 0) != (l.Days+l.Years > 0) || l.Days > 0 && l.Years > 0 || l.Days > MaxLockDays || l.Years > MaxLockYears:
			return nil, errf(Invalid, "a rule for locking has to have a mode, and either days, %d at most, or years, %d at most", MaxLockDays, MaxLockYears)
		}
		b.Lock = &LockRule{l.Mode, l.Days, l.Years}
	}
	t.in(b.ID)
	t.save(key(kBucket, []byte(b.Name)), b)
	(&View{t: t}).fill(b)
	return b, nil
}
