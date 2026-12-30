package meta

import (
	"slices"
)

func openSession(t *tx, r *OpenSession) (any, *Error) {
	if r.Gateway == "" {
		return nil, errf(Invalid, "session")
	}
	if old, ok := t.get(key(kGateway, []byte(r.Gateway))); ok {
		t.endSession(be8u(old))
	}
	s := &Session{ID: t.newID(), Gateway: r.Gateway, Kind: r.Kind, Renewed: t.now}
	t.save(key(kSession, be8(s.ID)), s)
	t.put(key(kGateway, []byte(r.Gateway)), be8(s.ID))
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
	var keys [][]byte
	var inos []uint64
	t.scan(key(kAnswer, be8(id)), nil, false, func(k, _ []byte) bool { keys = append(keys, k); return true })
	t.scan(key(kSessLock, be8(id)), nil, false, func(k, _ []byte) bool { inos = append(inos, be8u(k[9:])); return true })
	for _, ino := range inos {
		t.setLocks(ino, id, slices.DeleteFunc(t.locks(ino), func(l Lock) bool { return l.Session == id }))
	}
	for _, k := range keys {
		t.del(k)
	}
	t.del(key(kSession, be8(id)))
	if v, ok := t.get(key(kGateway, []byte(s.Gateway))); ok && be8u(v) == id {
		t.del(key(kGateway, []byte(s.Gateway)))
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

// conflict returns the first lock of another owner that is in l's way.
func conflict(locks []Lock, l *Lock) *Lock {
	for i := range locks {
		h := &locks[i]
		if !h.sameOwner(l) && h.Start < l.End && l.Start < h.End && (h.Exclusive || l.Exclusive) {
			return h
		}
	}
	return nil
}

// without takes l's range out of its owner's locks.
func without(locks []Lock, l *Lock) []Lock {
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

// with adds l to its owner's locks. Those of its kind that it touches become one
// with it, so a file locked piece by piece doesn't collect them.
func with(locks []Lock, l Lock) []Lock {
	out := make([]Lock, 0, len(locks)+1)
	for _, h := range without(locks, &l) {
		if h.sameOwner(&l) && h.Exclusive == l.Exclusive && (h.End == l.Start || l.End == h.Start) {
			l.Start, l.End = min(l.Start, h.Start), max(l.End, h.End)
		} else {
			out = append(out, h)
		}
	}
	return append(out, l)
}

func takeLock(t *tx, r *TakeLock) (any, *Error) {
	if t.sess == 0 || r.Lock.Start >= r.Lock.End {
		return nil, errf(Invalid, "lock")
	}
	if i, ok := t.inode(r.Ino); !ok || i.Unlinked > Removed {
		return nil, errf(Stale, "%d", r.Ino)
	}
	r.Lock.Session = t.sess
	locks := t.locks(r.Ino)
	if c := conflict(locks, &r.Lock); c != nil {
		return nil, &Error{Code: Locked, Lock: c}
	}
	if len(locks) >= 1024 {
		return nil, errf(TooBig, "locks on one file")
	}
	t.setLocks(r.Ino, t.sess, with(locks, r.Lock))
	return nil, nil
}

func dropLock(t *tx, r *DropLock) (any, *Error) {
	r.Lock.Session = t.sess
	t.setLocks(r.Ino, t.sess, without(t.locks(r.Ino), &r.Lock))
	return nil, nil
}

func dropLocks(t *tx, r *DropLocks) (any, *Error) {
	var inos []uint64
	t.scan(key(kSessLock, be8(t.sess)), nil, false, func(k, _ []byte) bool { inos = append(inos, be8u(k[9:])); return true })
	for _, ino := range inos {
		t.setLocks(ino, t.sess, slices.DeleteFunc(t.locks(ino), func(l Lock) bool {
			return l.Session == t.sess && l.Client == r.Client && (r.All || l.Owner == r.Owner)
		}))
	}
	return nil, nil
}

func putUser(t *tx, r *PutUser) (any, *Error) {
	if r.User.Key == "" || r.User.Name == "" || len(r.User.Secret) == 0 {
		return nil, errf(Invalid, "user")
	}
	t.save(key(kUser, []byte(r.User.Key)), &r.User)
	return nil, nil
}

func deleteUser(t *tx, r *DeleteUser) (any, *Error) {
	k := key(kUser, []byte(r.Key))
	if _, ok := t.get(k); !ok {
		return nil, errf(NoEntry, "user %s", r.Key)
	}
	t.del(k)
	return nil, nil
}
