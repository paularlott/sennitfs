package meta

import (
	"bytes"
	"slices"
)

func openSession(t *tx, r *OpenSession) (any, *Error) {
	if r.Gateway == "" {
		return nil, errf(Invalid, "session")
	}
	s := &Session{Gateway: r.Gateway, Kind: r.Kind, Renewed: t.now, Key: r.Key}
	if old, ok := t.get(s.name()); ok {
		t.endSession(be8u(old))
	}
	s.ID = t.newID()
	t.save(key(kSession, be8(s.ID)), s)
	t.put(s.name(), be8(s.ID))
	return s, nil
}

func renewSession(t *tx, r *RenewSession) (any, *Error) {
	s, ok := load[Session](t, key(kSession, be8(r.ID)))
	if !ok {
		return nil, errf(NoSession, "%d", r.ID)
	}
	s.Renewed = t.now
	t.save(key(kSession, be8(r.ID)), s)
	return nil, nil
}

func endSession(t *tx, r *EndSession) (any, *Error) {
	s, ok := load[Session](t, key(kSession, be8(r.ID)))
	if ok && (r.Renewed == 0 || r.Renewed == s.Renewed) {
		t.endSession(r.ID)
	}
	return nil, nil
}

func (t *tx) endSession(id uint64) {
	s, ok := load[Session](t, key(kSession, be8(id)))
	if !ok {
		return
	}
	t.sealAll(id)
	var keys [][]byte
	var inos []uint64
	t.scan(key(kAnswer, be8(id)), nil, false, func(k, _ []byte) bool { keys = append(keys, k); return true })
	t.scan(key(kSessLock, be8(id)), nil, false, func(k, _ []byte) bool { inos = append(inos, be8u(k[9:])); return true })
	for _, ino := range inos {
		if by, _ := t.keptBy(ino); by == id {
			// It mustn't give out any more, and who wants one waits until it knows.
			if i, ok := t.inode(ino); ok {
				t.in(i.Bucket)
			}
			t.held, t.ended = append(t.held, key(kLock, be8(ino))), id
		}
		t.setLocks(ino, id, slices.DeleteFunc(t.locks(ino), func(l Lock) bool { return l.Session == id }))
	}
	for _, k := range keys {
		t.del(k)
	}
	t.del(key(kSession, be8(id)))
	if v, ok := t.get(s.name()); ok && be8u(v) == id {
		t.del(s.name())
	}
}

func (t *tx) locks(ino uint64) []Lock {
	l, ok := load[[]Lock](t, key(kLock, be8(ino)))
	if !ok {
		return nil
	}
	return *l
}

func (t *tx) setLocks(ino, session uint64, l []Lock) {
	if len(l) == 0 {
		t.del(key(kLock, be8(ino)))
	} else {
		t.save(key(kLock, be8(ino)), l)
	}
	if slices.ContainsFunc(l, func(x Lock) bool { return x.Session == session }) {
		t.put(key(kSessLock, be8(session), be8(ino)), nil)
	} else {
		t.del(key(kSessLock, be8(session), be8(ino)))
	}
}

func (l *Lock) sameOwner(o *Lock) bool {
	return l.Session == o.Session && l.Client == o.Client && l.Owner == o.Owner
}

// Conflict returns the first lock of another owner that is in l's way. That a
// session keeps the locks is in the way of all others.
func Conflict(locks []Lock, l *Lock) *Lock {
	for i := range locks {
		h := &locks[i]
		if h.Kept != 0 && h.Session == l.Session {
			continue
		}
		if !h.sameOwner(l) && h.Start < l.End && l.Start < h.End && (h.Exclusive || l.Exclusive) {
			return h
		}
	}
	return nil
}

// WithoutLock takes l's range out of its owner's locks.
func WithoutLock(locks []Lock, l *Lock) []Lock {
	var out []Lock
	for _, h := range locks {
		if !h.sameOwner(l) || h.End <= l.Start || l.End <= h.Start {
			out = append(out, h)
			continue
		}
		if h.Start < l.Start {
			before := h
			before.End = l.Start
			out = append(out, before)
		}
		if l.End < h.End {
			after := h
			after.Start = l.End
			out = append(out, after)
		}
	}
	return out
}

// WithLock adds l to its owner's locks. Those of its kind that it touches become one
// with it, so a file locked piece by piece doesn't collect them.
func WithLock(locks []Lock, l Lock) []Lock {
	out := make([]Lock, 0, len(locks)+1)
	for _, h := range WithoutLock(locks, &l) {
		if h.sameOwner(&l) && h.Exclusive == l.Exclusive && (h.End == l.Start || l.End == h.Start) {
			l.Start, l.End = min(l.Start, h.Start), max(l.End, h.End)
		} else {
			out = append(out, h)
		}
	}
	return append(out, l)
}

// keptBy returns the session that keeps the locks of a file, 0 for none, and
// since when.
func (t *tx) keptBy(ino uint64) (session, since uint64) {
	for _, l := range t.locks(ino) {
		if l.Kept != 0 {
			return l.Session, l.Kept
		}
	}
	return 0, 0
}

// MaxLocks is the most locks one file can have.
const MaxLocks = 1024

func takeLock(t *tx, r *TakeLock) (any, *Error) {
	asks := r.Keep && r.Lock == Lock{}
	if t.sess == 0 || r.Lock.Start >= r.Lock.End && !asks || r.Lock.Kept != 0 {
		return nil, errf(Invalid, "lock")
	}
	if i, ok := t.inode(r.Ino); !ok || i.Unlinked > Removed {
		return nil, errf(Stale, "%d", r.Ino)
	}
	r.Lock.Session = t.sess
	locks := t.locks(r.Ino)
	if by, since := t.keptBy(r.Ino); by == t.sess {
		if !r.Keep { // it would be lost: only the session knows the others
			return nil, errf(Invalid, "the locks of file %d are kept by who asks", r.Ino)
		}
		return &LockTaken{since, slices.DeleteFunc(locks, func(l Lock) bool { return l.Kept != 0 })}, nil
	}
	if asks {
		return &LockTaken{}, nil
	}
	if c := Conflict(locks, &r.Lock); c != nil {
		return nil, &Error{Code: Locked, Lock: c}
	}
	if len(locks) >= MaxLocks {
		return nil, errf(TooBig, "locks on one file")
	}
	locks = WithLock(locks, r.Lock)
	if r.Keep && !slices.ContainsFunc(locks, func(l Lock) bool { return l.Session != t.sess }) {
		t.setLocks(r.Ino, t.sess, append(slices.Clone(locks), Lock{Session: t.sess, End: ^uint64(0), Exclusive: true, Kept: t.index}))
		return &LockTaken{t.index, locks}, nil
	}
	t.setLocks(r.Ino, t.sess, locks)
	return &LockTaken{}, nil
}

// giveLocks puts the locks a session gave out in the place of its keeping them.
// If it doesn't keep them it was asked for before, and others may have some now.
func giveLocks(t *tx, r *GiveLocks) (any, *Error) {
	if len(r.Locks) > MaxLocks {
		return nil, errf(TooBig, "locks on one file")
	}
	if by, since := t.keptBy(r.Ino); by != t.sess || since != r.Kept || since == 0 {
		return nil, nil
	}
	for n := range r.Locks {
		l := &r.Locks[n]
		if l.Session, l.Kept = t.sess, 0; l.Start >= l.End {
			return nil, errf(Invalid, "lock")
		}
	}
	t.setLocks(r.Ino, t.sess, r.Locks)
	return nil, nil
}

func dropLock(t *tx, r *DropLock) (any, *Error) {
	r.Lock.Session = t.sess
	if by, _ := t.keptBy(r.Ino); by == t.sess && by != 0 {
		return nil, errf(Invalid, "the locks of file %d are kept by who asks", r.Ino)
	}
	t.setLocks(r.Ino, t.sess, WithoutLock(t.locks(r.Ino), &r.Lock))
	return nil, nil
}

func dropLocks(t *tx, r *DropLocks) (any, *Error) {
	var inos []uint64
	t.scan(key(kSessLock, be8(t.sess)), nil, false, func(k, _ []byte) bool { inos = append(inos, be8u(k[9:])); return true })
	for _, ino := range inos {
		t.setLocks(ino, t.sess, slices.DeleteFunc(t.locks(ino), func(l Lock) bool {
			return l.Session == t.sess && l.Kept == 0 && l.Client == r.Client && (r.All || l.Owner == r.Owner)
		}))
	}
	return nil, nil
}

func putUser(t *tx, r *PutUser) (any, *Error) {
	if len(r.Was) > 0 {
		k := key(kUser, []byte(r.User.Key))
		u, ok := load[User](t, k)
		if !ok || u.UI == "" || !bytes.Equal(u.Password, r.Was) {
			return nil, errf(Denied, "the password was changed meanwhile")
		}
		if len(r.User.Password) == 0 {
			return nil, errf(Invalid, "a user of the web UI needs a password")
		}
		if u.Password = r.User.Password; !r.Rehash {
			u.Since = t.now
		}
		t.save(k, u)
		return nil, nil
	}
	if r.User.Key == "" || r.User.Name == "" || len(r.User.Secret) == 0 {
		return nil, errf(Invalid, "user")
	}
	k, u := key(kUser, []byte(r.User.Key)), &r.User
	if err := u.ids(); err != nil {
		return nil, err
	}
	old, had := load[User](t, k)
	if u.API = u.API && u.UI != ""; !u.API {
		u.APIToken = nil
	}
	switch u.UI {
	case "":
		u.Password, u.Since = nil, 0
	case UIRead, UIWrite:
		if len(u.Password) == 0 {
			return nil, errf(Invalid, "a user of the web UI needs a password")
		}
		for _, o := range all[User](&View{t}, kUser) {
			if o.Key != u.Key && o.UI != "" && o.Name == u.Name {
				return nil, errf(Exists, "another user of the web UI is named %s", u.Name)
			}
		}
		if u.Since = t.now; had && old.UI != "" && bytes.Equal(old.Password, u.Password) {
			u.Since = old.Since
		}
	default:
		return nil, errf(Invalid, "web UI access %q", u.UI)
	}
	u.Token = ""
	t.save(k, u)
	if x := t.tokenOf(u.Key); x != nil && x.User == u.Key {
		t.rights = true
		if x.controls() && !u.Control || !u.UsesToken() {
			t.dropKey(x)
		}
	}
	return nil, nil
}

func deleteUser(t *tx, r *DeleteUser) (any, *Error) {
	k := key(kUser, []byte(r.Key))
	if _, ok := t.get(k); !ok {
		return nil, errf(NoEntry, "user %s", r.Key)
	}
	if x := t.tokenOf(r.Key); x != nil && x.User == r.Key {
		t.dropKey(x)
	}
	t.del(k)
	return nil, nil
}
