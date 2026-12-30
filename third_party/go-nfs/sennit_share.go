package nfs

// What a file was opened for, and what an open keeps others from (NFSv4's share
// reservations). An open to read can't be used to write: Linux's client leaves it
// to the server to refuse O_TRUNC to somebody who may not write.
//
// Reservations hold among the clients of this server alone, and end with it. In a
// cluster, a client of another machine's server isn't kept out: they are for
// clients that can't open a file without asking for one. Programs that have to
// keep each other out use locks, which hold everywhere. Neither Linux nor macOS
// asks for them.

const nfs4ShareBoth = nfs4ShareAccessRead | nfs4ShareAccessWrite // also of what is denied

func (sm *nfs4StateManager) setDeny(st *nfs4State, deny uint32) {
	if st.deny != 0 {
		sm.denies--
	}
	if deny != 0 {
		sm.denies++
	}
	st.deny = deny
}

// sharedLocked says whether a file can be opened by an owner. An open is looked at
// with all others only if one of them denies something, so nearly never.
func (sm *nfs4StateManager) sharedLocked(owner *nfs4Owner, path string, access, deny uint32) bool {
	if deny == 0 && sm.denies == 0 {
		return true
	}
	for _, st := range sm.states {
		if st.kind == nfs4OpenState && st.path == path && (owner == nil || st.owner != *owner) && (st.deny&access != 0 || st.access&deny != 0) {
			return false
		}
	}
	return true
}

// mayShare is asked before a file that is there is changed by opening it.
func (sm *nfs4StateManager) mayShare(owner nfs4Owner, path string, access, deny uint32) nfs4Status {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.sweepLocked()
	if !sm.sharedLocked(&owner, path, access, deny) {
		return nfs4ErrShareDenied
	}
	return nfs4OK
}

// openFor is open that remembers what for. An owner that opens a file again may do
// what either allows, and denies what either does.
func (sm *nfs4StateManager) openFor(owner nfs4Owner, path string, access, deny uint32) (nfs4StateID, nfs4Status) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if status := sm.checkClientLocked(owner.ClientID); status != nfs4OK {
		return nfs4StateID{}, status
	}
	if !sm.sharedLocked(&owner, path, access, deny) {
		return nfs4StateID{}, nfs4ErrShareDenied
	}
	st := sm.ownerStateLocked(nfs4OpenState, owner, path)
	st.access |= access
	sm.setDeny(st, st.deny|deny)
	return st.advance(), nfs4OK
}

// downgrade narrows an open.
func (sm *nfs4StateManager) downgrade(id nfs4StateID, access, deny uint32) (nfs4StateID, nfs4Status) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	st, status := sm.findCurrentLocked(nfs4OpenState, id)
	if status != nfs4OK {
		return nfs4StateID{}, status
	}
	if access == 0 || access&^st.access != 0 || deny&^st.deny != 0 {
		return nfs4StateID{}, nfs4ErrInval
	}
	st.access = access
	sm.setDeny(st, deny)
	return st.advance(), nfs4OK
}

// mayIO is checkIO for reading or writing a file.
func (sm *nfs4StateManager) mayIO(id nfs4StateID, path string, access uint32) nfs4Status {
	if status := sm.checkIO(id); status != nfs4OK {
		return status
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if id == nfs4AnonymousStateID || id == nfs4BypassStateID {
		if !sm.sharedLocked(nil, path, access, 0) {
			return nfs4ErrLocked
		}
		return nfs4OK
	}
	st := sm.states[id.Other]
	if st != nil && st.kind == nfs4OpenState && access == nfs4ShareAccessWrite && st.access == nfs4ShareAccessRead {
		return nfs4ErrOpenMode
	}
	return nfs4OK
}
