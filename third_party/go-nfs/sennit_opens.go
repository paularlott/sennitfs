package nfs

import (
	"maps"
	"slices"
)

// What a file was opened for, and what is left when it is closed. Linux's client
// leaves it to the server to refuse O_TRUNC to somebody who may not write: it sends
// SETATTR with an open that is for reading.

const nfs4ShareBoth = nfs4ShareAccessRead | nfs4ShareAccessWrite

// nfs4ClosedMost is how many closed opens are remembered, to answer a client that
// asks again because its connection broke.
const nfs4ClosedMost = 1000

type nfs4Closed struct {
	seqid uint32 // of the request
	id    nfs4StateID
}

// LockHolder is what a ByteRangeLocker can be as well: it knows whether an owner has
// a lock on a file. Else it is taken to have one.
type LockHolder interface {
	Holds(owner LockOwner, path string) bool
}

// Holds makes it a LockHolder.
func (m *memoryLocker) Holds(owner LockOwner, path string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.files[path][owner]) > 0
}

// openFor is open that remembers what for. An owner that opens a file again may do
// what either allows.
func (sm *nfs4StateManager) openFor(owner nfs4Owner, path string, access uint32) (nfs4StateID, nfs4Status) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if status := sm.checkClientLocked(owner.ClientID); status != nfs4OK {
		return nfs4StateID{}, status
	}
	st := sm.ownerStateLocked(nfs4OpenState, owner, path)
	st.access |= access
	st.opened |= 1 << access
	return st.advance(), nfs4OK
}

// downgrade narrows an open, to what one or more of the OPENs it is made of were
// for (RFC 7530 section 16.19).
func (sm *nfs4StateManager) downgrade(id nfs4StateID, path string, access, deny uint32) (nfs4StateID, nfs4Status) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	st, status := sm.findCurrentLocked(nfs4OpenState, id)
	switch {
	case status != nfs4OK:
		return nfs4StateID{}, status
	case st.path != path:
		return nfs4StateID{}, nfs4ErrBadStateID
	}
	var left, all uint32
	for a := uint32(1); a <= nfs4ShareBoth; a++ {
		if st.opened&(1<<a) != 0 && a&^access == 0 {
			left, all = left|1<<a, all|a
		}
	}
	if access == 0 || all != access || deny != nfs4ShareDenyNone { // no open denied anything
		return nfs4StateID{}, nfs4ErrInval
	}
	st.access, st.opened = access, left
	return st.advance(), nfs4OK
}

// mayIO is checkIO for reading or writing a file.
func (sm *nfs4StateManager) mayIO(id nfs4StateID, path string, access uint32) nfs4Status {
	if status := sm.checkIO(id); status != nfs4OK || id == nfs4AnonymousStateID || id == nfs4BypassStateID {
		return status
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	st := sm.states[id.Other]
	switch {
	case st == nil || st.path != path:
		return nfs4ErrBadStateID
	case st.kind == nfs4LockState:
		if st = st.open; st == nil {
			return nfs4OK
		}
	}
	if access == nfs4ShareAccessWrite && st.access == nfs4ShareAccessRead {
		return nfs4ErrOpenMode
	}
	return nfs4OK
}

// closeFile is close that also lets go of the locks had under the open, and
// answers one that is asked again as before.
func (sm *nfs4StateManager) closeFile(id nfs4StateID, seqid uint32, path string) (nfs4StateID, nfs4Status) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if c, ok := sm.closed[id.Other]; ok && c.seqid == seqid {
		return c.id, nfs4OK
	}
	st, status := sm.findCurrentLocked(nfs4OpenState, id)
	switch {
	case status != nfs4OK:
		return nfs4StateID{}, status
	case st.path != path:
		return nfs4StateID{}, nfs4ErrBadStateID
	}
	for _, l := range slices.Collect(maps.Keys(st.locks)) {
		o := l.owner.lockerOwner()
		var err error
		sm.unlocked(func() {
			if h, ok := sm.locker.(LockHolder); !ok || h.Holds(o, path) {
				err = sm.locker.Unlock(o, path, LockRange{End: nfs4LengthEOF})
			}
		})
		if err != nil {
			return nfs4StateID{}, nfs4LockerError(err)
		}
		sm.dropStateLocked(l)
	}
	if sm.states[id.Other] != st { // it ended meanwhile
		return nfs4StateID{}, nfs4ErrBadStateID
	}
	next := st.advance()
	sm.dropStateLocked(st)
	if len(sm.closedOrder) >= nfs4ClosedMost {
		delete(sm.closed, sm.closedOrder[0])
		sm.closedOrder = sm.closedOrder[1:]
	}
	if sm.closed == nil {
		sm.closed = map[[nfs4OtherSize]byte]nfs4Closed{}
	}
	sm.closed[id.Other] = nfs4Closed{seqid, next}
	sm.closedOrder = append(sm.closedOrder, id.Other)
	return next, nfs4OK
}

// lockFor is lock, for an open of that file. The open knows its locks then.
func (sm *nfs4StateManager) lockFor(open nfs4StateID, owner nfs4Owner, path string, r LockRange) (nfs4StateID, *nfs4LockDenied, nfs4Status) {
	of := func() *nfs4State {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		return sm.states[open.Other]
	}
	st := of()
	if st != nil && st.kind == nfs4OpenState && st.path != path {
		return nfs4StateID{}, nil, nfs4ErrBadStateID
	}
	id, denied, status := sm.lock(open, owner, path, r)
	if status != nfs4OK || st == nil {
		return id, denied, status
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if l := sm.states[id.Other]; l != nil && l.open == nil {
		l.open = st
		if st.locks == nil {
			st.locks = map[*nfs4State]bool{}
		}
		st.locks[l] = true
	}
	return id, nil, nfs4OK
}
