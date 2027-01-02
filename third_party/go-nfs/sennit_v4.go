package nfs

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"time"
)

// nfs4BackendState is a COMPOUND's current and saved files, by number. They are
// only looked at by the operations that use them, so CLOSE and LOCKU work for a
// file that is gone.
type nfs4BackendState struct {
	cur, saved       uint64
	hasCur, hasSaved bool
	closed           bool // a CLOSE came before
	cred             *Cred
}

type nfs4BackendOp func(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status

// nfs4BackendOps answer the operations on files when there is a Backend.
var nfs4BackendOps = map[nfs4Op]nfs4BackendOp{
	nfs4OpAccess:        nfs4bAccess,
	nfs4OpClose:         nfs4bClose,
	nfs4OpCommit:        nfs4bCommit,
	nfs4OpCreate:        nfs4bCreate,
	nfs4OpGetAttr:       nfs4bGetAttr,
	nfs4OpGetFH:         nfs4bGetFH,
	nfs4OpLink:          nfs4bLink,
	nfs4OpLock:          nfs4bLock,
	nfs4OpLockT:         nfs4bLockT,
	nfs4OpLockU:         nfs4bLockU,
	nfs4OpLookup:        nfs4bLookup,
	nfs4OpLookupP:       nfs4bLookupP,
	nfs4OpNVerify:       nfs4bNVerify,
	nfs4OpOpen:          nfs4bOpen,
	nfs4OpOpenConfirm:   nfs4bOpenConfirm,
	nfs4OpOpenDowngrade: nfs4bOpenDowngrade,
	nfs4OpPutFH:         nfs4bPutFH,
	nfs4OpPutPubFH:      nfs4bPutRootFH,
	nfs4OpPutRootFH:     nfs4bPutRootFH,
	nfs4OpRead:          nfs4bRead,
	nfs4OpReadDir:       nfs4bReadDir,
	nfs4OpReadLink:      nfs4bReadLink,
	nfs4OpRemove:        nfs4bRemove,
	nfs4OpRename:        nfs4bRename,
	nfs4OpRestoreFH:     nfs4bRestoreFH,
	nfs4OpSaveFH:        nfs4bSaveFH,
	nfs4OpSecInfo:       nfs4bSecInfo,
	nfs4OpSetAttr:       nfs4bSetAttr,
	nfs4OpVerify:        nfs4bVerify,
	nfs4OpWrite:         nfs4bWrite,
}

// nfs4Handler is the handler of an operation.
func (w *response) nfs4Handler(op nfs4Op) (nfs4OpHandler, bool) {
	if b := w.Server.Backend; b != nil {
		if fn := nfs4BackendOps[op]; fn != nil {
			return func(c *nfs4Compound, args io.Reader, res io.Writer) nfs4Status { return fn(c, b, args, res) }, true
		}
	}
	h, ok := nfs4OpHandlers[op]
	return h, ok
}

func nfs4bStatus(err error) nfs4Status {
	if err == nil {
		return nfs4OK
	}
	Log.Debugf("nfs4: %v", err)
	return nfs4StatusFromNFS3(backendStatus(err))
}

// file reads an operation's arguments, and returns the current file.
func (c *nfs4Compound) file(args io.Reader, v any) (uint64, nfs4Status) {
	if v != nil {
		if st := nfs4Decode(args, v); st != nfs4OK {
			return 0, st
		}
	}
	if !c.b.hasCur {
		return 0, nfs4ErrNoFileHandle
	}
	return c.b.cur, nfs4OK
}

func (c *nfs4Compound) setFile(ino uint64) { c.b.cur, c.b.hasCur = ino, true }

// callerCred is decoded once for each COMPOUND.
func (c *nfs4Compound) callerCred() *Cred {
	if c.b.cred == nil {
		c.b.cred = c.w.cred()
	}
	return c.b.cred
}

func (c *nfs4Compound) gone(b Backend, ino uint64) bool {
	_, err := b.GetAttr(c.ctx, ino)
	return err != nil && backendStatus(err) == NFSStatusStale
}

// nfs4bName checks a component4.
func nfs4bName(name string) nfs4Status {
	switch {
	case name == "":
		return nfs4ErrInval
	case len(name) > PathNameMax:
		return nfs4ErrNameTooLong
	}
	return nfs4Component(name)
}

// nfs4bPath is what a file's open and lock state is kept under.
func nfs4bPath(ino uint64) string { return strconv.FormatUint(ino, 10) }

func nfs4bAccess(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4AccessArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	a, err := b.GetAttr(c.ctx, ino)
	if err != nil {
		return nfs4bStatus(err)
	}
	known := uint32(nfs4AccessRead | nfs4AccessModify | nfs4AccessExtend | nfs4AccessExecute)
	if a.Type == FileTypeDirectory {
		known = nfs4AccessRead | nfs4AccessModify | nfs4AccessExtend | nfs4AccessLookup | nfs4AccessDelete
	}
	known &= req.Access
	return nfs4Encode(res, nfs4AccessRes{Supported: known, Access: known & a.Access(c.callerCred())})
}

func nfs4bClose(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4CloseArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	id, st := c.w.Server.nfs4State().closeFile(req.StateID, req.Seqid, nfs4bPath(ino))
	if st == nfs4ErrBadStateID && c.gone(b, ino) {
		st = nfs4ErrNoEnt // see nfs4OnClose
	}
	c.b.closed = true
	if st != nfs4OK {
		return st
	}
	return nfs4Encode(res, id)
}

func nfs4bCommit(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4CommitArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	verf, err := b.Commit(c.ctx, ino)
	if err != nil {
		return nfs4bStatus(err)
	}
	if st := nfs4bRegular(c, b, ino); st != nfs4OK {
		return st
	}
	return nfs4Encode(res, verf)
}

// nfs4bRegular says what is wrong with a file that has to be a regular one, and
// there.
func nfs4bRegular(c *nfs4Compound, b Backend, ino uint64) nfs4Status {
	a, err := b.GetAttr(c.ctx, ino)
	switch {
	case err != nil:
		return nfs4bStatus(err)
	case a.Type == FileTypeDirectory:
		return nfs4ErrIsDir
	case a.Type != FileTypeRegular:
		return nfs4ErrInval
	}
	return nfs4OK
}

// nfs4bLockable checks that it is a file the caller may lock.
func nfs4bLockable(c *nfs4Compound, b Backend, ino uint64) nfs4Status {
	if st := nfs4bRegular(c, b, ino); st != nfs4OK {
		return st
	}
	a, err := b.GetAttr(c.ctx, ino)
	if err != nil {
		return nfs4bStatus(err)
	}
	if !a.MayLock(c.callerCred()) {
		return nfs4ErrAccess
	}
	return nfs4OK
}

// nfs4bChange says how a folder changed. It is never called atomic: another
// server may have changed it as well, and the client has to look.
func nfs4bChange(m *Made) nfs4ChangeInfo {
	return nfs4ChangeInfo{Before: m.DirChange - 1, After: m.DirChange}
}

func nfs4bCreate(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4CreateArgs
	dir, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if st := nfs4bName(req.Name); st != nfs4OK {
		return st
	}
	set, st := nfs4DecodeSetAttrs(req.Attrs)
	if st != nfs4OK {
		return st
	}
	var m *Made
	var err error
	switch req.Type {
	case FileTypeDirectory:
		m, err = b.Mkdir(c.ctx, c.callerCred(), dir, req.Name, &set.attrs)
	case FileTypeLink:
		m, err = b.Symlink(c.ctx, c.callerCred(), dir, req.Name, req.LinkData, &set.attrs)
	case FileTypeBlock:
		m, err = b.Mknod(c.ctx, c.callerCred(), dir, req.Name, req.Type, req.BlkData, &set.attrs)
	case FileTypeCharacter:
		m, err = b.Mknod(c.ctx, c.callerCred(), dir, req.Name, req.Type, req.ChrData, &set.attrs)
	case FileTypeSocket, FileTypeFIFO:
		m, err = b.Mknod(c.ctx, c.callerCred(), dir, req.Name, req.Type, [2]uint32{}, &set.attrs)
	default:
		return nfs4ErrBadType
	}
	if err != nil {
		return nfs4bStatus(err)
	}
	c.setFile(m.Attr.Ino)
	return nfs4Encode(res, nfs4CreateRes{CInfo: nfs4bChange(m), AttrSet: set.mask})
}

func nfs4bGetAttr(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4GetAttrArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	a, err := b.GetAttr(c.ctx, ino)
	if err != nil {
		if st = nfs4bStatus(err); st == nfs4ErrStale && c.b.closed {
			st = nfs4ErrNoEnt // see nfs4OnGetAttr
		}
		return st
	}
	attrs, st := nfs4bAttrs(c, b, a, req.Request)
	if st != nfs4OK {
		return st
	}
	return nfs4Encode(res, attrs)
}

func nfs4bGetFH(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	ino, st := c.file(args, nil)
	if st != nfs4OK {
		return st
	}
	return nfs4Encode(res, b.Handle(ino))
}

// nfs4bLink: the file is the saved one, the folder the current one.
func nfs4bLink(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4LinkArgs
	dir, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if !c.b.hasSaved {
		return nfs4ErrNoFileHandle
	}
	if st := nfs4bName(req.Name); st != nfs4OK {
		return st
	}
	m, err := b.Link(c.ctx, c.callerCred(), c.b.saved, dir, req.Name)
	if err != nil {
		return nfs4bStatus(err)
	}
	return nfs4Encode(res, nfs4bChange(m))
}

func nfs4bLock(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4LockArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if req.Reclaim {
		// Locks end with the server's session, and another client may have
		// had the range since, through this server or another. Granting it
		// again would hide that from a program that relied on it.
		return nfs4ErrNoGrace
	}
	r, st := nfs4LockRange(req.Offset, req.Length, req.LockType)
	if st != nfs4OK {
		return st
	}
	if st := nfs4bLockable(c, b, ino); st != nfs4OK {
		return st
	}
	sm := c.w.Server.nfs4State()
	var id nfs4StateID
	var denied *nfs4LockDenied
	if req.Locker.NewLockOwner {
		o := req.Locker.OpenOwner
		id, denied, st = sm.lockFor(o.OpenStateID, o.LockOwner, nfs4bPath(ino), r)
	} else {
		id, denied, st = sm.lockByStateID(req.Locker.LockOwner.LockStateID, nfs4bPath(ino), r)
	}
	switch st {
	case nfs4OK:
		return nfs4Encode(res, id)
	case nfs4ErrDenied:
		if e := nfs4Encode(res, denied); e != nfs4OK {
			return e
		}
	}
	return st
}

func nfs4bLockT(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4LockTArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	r, st := nfs4LockRange(req.Offset, req.Length, req.LockType)
	if st != nfs4OK {
		return st
	}
	if st := nfs4bLockable(c, b, ino); st != nfs4OK {
		return st
	}
	denied, st := c.w.Server.nfs4State().test(req.Owner, nfs4bPath(ino), r)
	if st == nfs4ErrDenied {
		if e := nfs4Encode(res, denied); e != nfs4OK {
			return e
		}
	}
	return st
}

func nfs4bLockU(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4LockUArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	r, st := nfs4LockRange(req.Offset, req.Length, req.LockType)
	if st != nfs4OK {
		return st
	}
	id, st := c.w.Server.nfs4State().unlock(req.StateID, nfs4bPath(ino), r)
	if st == nfs4ErrBadStateID && c.gone(b, ino) {
		st = nfs4ErrNoEnt // see nfs4OnLockU
	}
	if st != nfs4OK {
		return st
	}
	return nfs4Encode(res, id)
}

func nfs4bLookup(c *nfs4Compound, b Backend, args io.Reader, _ io.Writer) nfs4Status {
	var req nfs4LookupArgs
	dir, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if st := nfs4bName(req.Name); st != nfs4OK {
		return st
	}
	a, err := b.Lookup(c.ctx, c.callerCred(), dir, req.Name)
	if err != nil {
		return nfs4bNotDir(c, b, dir, err)
	}
	c.setFile(a.Ino)
	return nfs4OK
}

// nfs4bNotDir is the status when what a name was looked up in isn't a folder: a
// client is told of a symbolic link, to follow it.
func nfs4bNotDir(c *nfs4Compound, b Backend, dir uint64, err error) nfs4Status {
	st := nfs4bStatus(err)
	if st == nfs4ErrNotDir {
		if a, err := b.GetAttr(c.ctx, dir); err == nil && a.Type == FileTypeLink {
			return nfs4ErrSymlink
		}
	}
	return st
}

// nfs4bSecInfo is nfs4OnSecInfo for a name that is looked for.
func nfs4bSecInfo(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4SecInfoArgs
	dir, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if st := nfs4bName(req.Name); st != nfs4OK {
		return st
	}
	if _, err := b.Lookup(c.ctx, c.callerCred(), dir, req.Name); err != nil {
		return nfs4bStatus(err)
	}
	return nfs4Encode(res, []AuthFlavor{AuthFlavorUnix, AuthFlavorNull})
}

// nfs4bSame compares attributes with those a client gives.
func nfs4bSame(c *nfs4Compound, b Backend, args io.Reader) nfs4Status {
	var req nfs4FAttr
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	for _, id := range req.Mask.attrs() {
		if !nfs4SupportedAttrs.has(id) {
			return nfs4ErrAttrNotSupp
		}
		if id == nfs4AttrRDAttrError {
			return nfs4ErrInval
		}
	}
	a, err := b.GetAttr(c.ctx, ino)
	if err != nil {
		return nfs4bStatus(err)
	}
	is, st := nfs4bAttrs(c, b, a, req.Mask)
	if st != nfs4OK {
		return st
	}
	if bytes.Equal(is.Vals, req.Vals) {
		return nfs4ErrSame
	}
	return nfs4ErrNotSame
}

func nfs4bVerify(c *nfs4Compound, b Backend, args io.Reader, _ io.Writer) nfs4Status {
	if st := nfs4bSame(c, b, args); st != nfs4ErrSame {
		return st
	}
	return nfs4OK
}

func nfs4bNVerify(c *nfs4Compound, b Backend, args io.Reader, _ io.Writer) nfs4Status {
	if st := nfs4bSame(c, b, args); st != nfs4ErrNotSame {
		return st
	}
	return nfs4OK
}

func nfs4bLookupP(c *nfs4Compound, b Backend, args io.Reader, _ io.Writer) nfs4Status {
	dir, st := c.file(args, nil)
	if st != nfs4OK {
		return st
	}
	if dir == b.Root() {
		return nfs4ErrNoEnt
	}
	a, err := b.Lookup(c.ctx, c.callerCred(), dir, "..")
	if err != nil {
		return nfs4bStatus(err)
	}
	c.setFile(a.Ino)
	return nfs4OK
}

func nfs4bOpen(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4OpenArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if req.ShareDeny != nfs4ShareDenyNone {
		// Other servers have the same files, and this one can't keep their
		// clients out. There is no way to say so but to refuse.
		return nfs4ErrNotSupp
	}
	if req.ShareAccess == 0 || req.ShareAccess&^nfs4ShareBoth != 0 || req.OpenType > nfs4OpenCreate {
		return nfs4ErrInval
	}
	sm := c.w.Server.nfs4State()
	if st := sm.checkClient(req.Owner.ClientID); st != nfs4OK {
		return st
	}

	out := nfs4OpenRes{RFlags: nfs4OpenResultLocktypePosix, Delegation: nfs4OpenDelegateNone}
	var open uint32
	if req.ShareAccess&nfs4ShareAccessRead != 0 {
		open |= MayRead
	}
	if req.ShareAccess&nfs4ShareAccessWrite != 0 {
		open |= MayWrite
	}
	var a *Attr
	var err error
	switch {
	case req.Claim == nfs4ClaimPrevious:
		// An open holds nothing here that another could have taken, so it
		// is given again at any time (see nfs4Reclaim). Locks aren't.
		if req.DelegateType != nfs4OpenDelegateNone {
			return nfs4ErrReclaimBad
		}
		if a, err = b.GetAttr(c.ctx, ino); err != nil {
			return nfs4bStatus(err)
		}
		if !a.MayIO(c.callerCred(), open) { // it was opened before
			return nfs4ErrAccess
		}
	case req.Claim != nfs4ClaimNull:
		return nfs4ErrNotSupp
	default:
		if st := nfs4bName(req.File); st != nfs4OK {
			return st
		}
		var m *Made
		if req.OpenType == nfs4OpenCreate {
			var set nfs4SetAttrs
			r := &CreateRequest{Open: open}
			switch req.How.Mode {
			case nfs4CreateUnchecked:
				set, st = nfs4DecodeSetAttrs(req.How.UncheckedAttrs)
			case nfs4CreateGuarded:
				r.How = Guarded
				set, st = nfs4DecodeSetAttrs(req.How.GuardedAttrs)
			case nfs4CreateExclusive:
				r.How, r.Verifier = Exclusive, req.How.Verifier // and no attributes set
			default:
				return nfs4ErrInval
			}
			if st != nfs4OK {
				return st
			}
			r.Set = set.attrs
			if m, err = b.Create(c.ctx, c.callerCred(), ino, req.File, r); err != nil {
				return nfs4bStatus(err)
			}
			a, out.AttrSet = m.Attr, set.mask
			if !m.New && r.How == Unchecked {
				out.AttrSet = nil
				if set.attrs.SetSize != nil && *set.attrs.SetSize == 0 {
					out.AttrSet = nfs4BitmapOf(nfs4AttrSize)
				}
			}
		} else if a, err = b.Lookup(c.ctx, c.callerCred(), ino, req.File); err != nil {
			return nfs4bStatus(err)
		} else if a.Type == FileTypeRegular && !a.MayOpen(c.callerCred(), open) {
			return nfs4ErrAccess
		}
		if m != nil && m.New {
			out.CInfo = nfs4bChange(m)
		} else {
			// Before and after are the same: clients take a difference to
			// mean that the file is new.
			d, err := b.GetAttr(c.ctx, ino)
			if err != nil {
				return nfs4bStatus(err)
			}
			out.CInfo = nfs4ChangeInfo{Before: d.Change, After: d.Change}
		}
	}
	switch a.Type {
	case FileTypeRegular:
	case FileTypeDirectory:
		return nfs4ErrIsDir
	default:
		return nfs4ErrSymlink
	}
	if out.StateID, st = sm.openFor(req.Owner, nfs4bPath(a.Ino), req.ShareAccess); st != nfs4OK {
		return st
	}
	c.setFile(a.Ino)
	return nfs4Encode(res, out)
}

func nfs4bOpenConfirm(c *nfs4Compound, _ Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4OpenConfirmArgs
	if _, st := c.file(args, &req); st != nfs4OK {
		return st
	}
	id, st := c.w.Server.nfs4State().updateOpen(req.StateID)
	if st != nfs4OK {
		return st
	}
	return nfs4Encode(res, id)
}

func nfs4bOpenDowngrade(c *nfs4Compound, _ Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4OpenDowngradeArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	id, st := c.w.Server.nfs4State().downgrade(req.StateID, nfs4bPath(ino), req.ShareAccess, req.ShareDeny)
	if st != nfs4OK {
		return st
	}
	return nfs4Encode(res, id)
}

// nfs4bPutFH doesn't look whether the file is there: what uses it does.
func nfs4bPutFH(c *nfs4Compound, b Backend, args io.Reader, _ io.Writer) nfs4Status {
	var req nfs4PutFHArgs
	if st := nfs4Decode(args, &req); st != nfs4OK {
		return st
	}
	ino, err := b.FromHandle(req.Handle)
	if err != nil {
		return nfs4bStatus(err)
	}
	c.setFile(ino)
	return nfs4OK
}

func nfs4bPutRootFH(c *nfs4Compound, b Backend, _ io.Reader, _ io.Writer) nfs4Status {
	c.setFile(b.Root())
	return nfs4OK
}

func nfs4bRead(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4ReadArgs
	ino, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if st := c.w.Server.nfs4State().mayIO(req.StateID, nfs4bPath(ino), nfs4ShareAccessRead); st != nfs4OK {
		return st
	}
	p := make([]byte, min(req.Count, nfs4MaxRead))
	n, eof, _, err := b.Read(c.ctx, c.callerCred(), ino, p, req.Offset)
	if err != nil {
		return nfs4bStatus(err)
	}
	return nfs4Encode(res, nfs4ReadRes{EOF: eof, Data: p[:n]})
}

func nfs4bReadDir(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4ReadDirArgs
	dir, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if req.Cookie == 1 || req.Cookie == 2 {
		return nfs4ErrBadCookie // reserved
	}
	if nfs4bSetOnly(req.AttrRequest) {
		return nfs4ErrInval
	}
	if req.MaxCount < 16 {
		return nfs4ErrTooSmall // for an empty folder
	}
	limit := int(min(req.MaxCount, maxTransfer))
	// An entry is at least 24 bytes, and with a handle clients ask for all else too:
	// then it is about 200. What doesn't fit has to be read again.
	size := 120
	if req.AttrRequest.has(nfs4AttrFileHandle) {
		size = 200
	}
	list, eof, err := b.ReadDir(c.ctx, c.callerCred(), dir, req.Cookie, limit/size+1)
	if err != nil {
		return nfs4bStatus(err)
	}
	var entries bytes.Buffer
	for _, e := range list {
		attrs, st := nfs4bAttrs(c, b, e.Attr, req.AttrRequest)
		if st != nfs4OK {
			return st
		}
		at := entries.Len()
		if xdrPut(&entries, nfs4DirEntry{Follows: true, Cookie: e.Cookie, Name: e.Name, Attrs: attrs}) != nil {
			return nfs4ErrServerFault
		}
		if entries.Len()+16 > limit { // the verifier and the end
			if at == 0 {
				return nfs4ErrTooSmall
			}
			entries.Truncate(at)
			eof = false
			break
		}
	}
	if st := nfs4Encode(res, uint64(0)); st != nfs4OK {
		return st
	}
	if _, err := res.Write(entries.Bytes()); err != nil {
		return nfs4ErrServerFault
	}
	return nfs4Encode(res, nfs4DirListEnd{EOF: eof})
}

func nfs4bReadLink(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	ino, st := c.file(args, nil)
	if st != nfs4OK {
		return st
	}
	a, err := b.GetAttr(c.ctx, ino)
	if err != nil {
		return nfs4bStatus(err)
	}
	if a.Type != FileTypeLink {
		return nfs4ErrInval
	}
	return nfs4Encode(res, a.Target)
}

func nfs4bRemove(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4RemoveArgs
	dir, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if st := nfs4bName(req.Name); st != nfs4OK {
		return st
	}
	if err := b.Remove(c.ctx, c.callerCred(), dir, req.Name, RemoveAny); err != nil {
		return nfs4bStatus(err)
	}
	m := &Made{DirChange: 1}
	if d, err := b.GetAttr(c.ctx, dir); err == nil { // it is removed, whatever this says
		m.DirChange = d.Change
	}
	return nfs4Encode(res, nfs4bChange(m))
}

func nfs4bRename(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4RenameArgs
	to, st := c.file(args, &req)
	if st != nfs4OK {
		return st
	}
	if !c.b.hasSaved {
		return nfs4ErrNoFileHandle
	}
	for _, n := range []string{req.OldName, req.NewName} {
		if st := nfs4bName(n); st != nfs4OK {
			return st
		}
	}
	change, err := b.Rename(c.ctx, c.callerCred(), c.b.saved, req.OldName, to, req.NewName)
	if err != nil {
		return nfs4bStatus(err)
	}
	i := nfs4bChange(&Made{DirChange: change})
	if c.b.saved == to && req.OldName == req.NewName {
		i.Before = i.After
	}
	return nfs4Encode(res, nfs4RenameRes{Source: i, Target: i})
}

func nfs4bRestoreFH(c *nfs4Compound, _ Backend, _ io.Reader, _ io.Writer) nfs4Status {
	if !c.b.hasSaved {
		return nfs4ErrRestoreFH
	}
	c.setFile(c.b.saved)
	return nfs4OK
}

func nfs4bSaveFH(c *nfs4Compound, _ Backend, args io.Reader, _ io.Writer) nfs4Status {
	ino, st := c.file(args, nil)
	if st != nfs4OK {
		return st
	}
	c.b.saved, c.b.hasSaved = ino, true
	return nfs4OK
}

func nfs4bSetAttr(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var mask nfs4Bitmap // sent whatever the status
	st := func() nfs4Status {
		var req nfs4SetAttrArgs
		ino, st := c.file(args, &req)
		if st != nfs4OK {
			return st
		}
		set, st := nfs4DecodeSetAttrs(req.Attrs)
		if st != nfs4OK {
			return st
		}
		if set.attrs.SetSize != nil { // the stateid is only for that
			if st := c.w.Server.nfs4State().mayIO(req.StateID, nfs4bPath(ino), nfs4ShareAccessWrite); st != nfs4OK {
				return st
			}
		}
		if _, err := b.SetAttr(c.ctx, c.callerCred(), ino, &SetRequest{SetFileAttributes: set.attrs, NotOpen: req.StateID == nfs4AnonymousStateID || req.StateID == nfs4BypassStateID}); err != nil {
			return nfs4bStatus(err)
		}
		mask = set.mask
		return nfs4OK
	}()
	if e := nfs4Encode(res, mask); st == nfs4OK {
		st = e
	}
	return st
}

func nfs4bWrite(c *nfs4Compound, b Backend, args io.Reader, res io.Writer) nfs4Status {
	var req nfs4WriteArgs
	if err := xdrReadLimited(args, &req, nfs4MaxWrite); err != nil {
		return nfs4ErrBadXDR
	}
	ino, st := c.file(nil, nil)
	if st != nfs4OK {
		return st
	}
	if req.Stable > uint32(fileSync) {
		return nfs4ErrInval
	}
	epoch := b.Epoch()
	if st := c.w.Server.nfs4State().mayIO(req.StateID, nfs4bPath(ino), nfs4ShareAccessWrite); st != nfs4OK {
		return st
	}
	how := unstable
	if req.Stable != uint32(unstable) {
		how = fileSync
	}
	_, verf, err := b.Write(c.ctx, &WriteRequest{Cred: c.callerCred(), Ino: ino, Off: req.Offset, Data: req.Data, Stable: how == fileSync, Epoch: epoch})
	if err != nil {
		return nfs4bStatus(err)
	}
	return nfs4Encode(res, nfs4WriteRes{Count: uint32(len(req.Data)), Committed: uint32(how), Verf: verf})
}

// nfs4bSetOnly says whether attributes that can only be set are asked for.
func nfs4bSetOnly(request nfs4Bitmap) bool {
	return request.has(nfs4AttrTimeAccessSet) || request.has(nfs4AttrTimeModifySet)
}

// nfs4bAttrs encodes the attributes asked for, as nfs4BuildAttrs does.
func nfs4bAttrs(c *nfs4Compound, b Backend, a *Attr, request nfs4Bitmap) (nfs4FAttr, nfs4Status) {
	if nfs4bSetOnly(request) {
		return nfs4FAttr{}, nfs4ErrInval
	}
	var space *FSStat
	var out nfs4FAttr
	var vals bytes.Buffer
	vals.Grow(256) // what clients ask for with a listing takes less
	out.Mask = make(nfs4Bitmap, 0, len(nfs4SupportedAttrs))
	for id := nfs4Attr(0); int(id) < 32*len(nfs4SupportedAttrs); id++ {
		if !request.has(id) || !nfs4SupportedAttrs.has(id) {
			continue
		}
		switch id {
		case nfs4AttrFilesAvail, nfs4AttrFilesFree, nfs4AttrFilesTotal, nfs4AttrSpaceAvail, nfs4AttrSpaceFree, nfs4AttrSpaceTotal:
			if space == nil {
				var err error
				if space, err = b.FSStat(c.ctx, a.Ino); err != nil {
					return nfs4FAttr{}, nfs4bStatus(err)
				}
			}
		}
		var v any
		switch id {
		case nfs4AttrSupportedAttrs:
			v = nfs4SupportedAttrs
		case nfs4AttrType:
			v = uint32(a.Type)
		case nfs4AttrFHExpireType, nfs4AttrACLSupport:
			v = uint32(0)
		case nfs4AttrChange:
			v = a.Change
		case nfs4AttrSize, nfs4AttrSpaceUsed:
			v = a.Size
		case nfs4AttrNamedAttr, nfs4AttrCaseInsensitive, nfs4AttrHidden, nfs4AttrSystem:
			v = false
		case nfs4AttrFSID:
			v = nfs4FSID{Major: backendFSID, Minor: 0}
		case nfs4AttrLinkSupport, nfs4AttrSymlinkSupport, nfs4AttrUniqueHandles, nfs4AttrCasePreserving, nfs4AttrChownRestricted,
			nfs4AttrHomogeneous, nfs4AttrNoTrunc, nfs4AttrCanSetTime:
			v = true
		case nfs4AttrLeaseTime:
			v = uint32(nfs4LeaseTimeSecs)
			if l := c.w.Server.NFSv4Lease; l > 0 {
				v = uint32(l / time.Second)
			}
		case nfs4AttrRDAttrError:
			v = nfs4OK
		case nfs4AttrFileHandle:
			v = b.Handle(a.Ino)
		case nfs4AttrFileID, nfs4AttrMountedOnFileID:
			v = a.Ino
		case nfs4AttrFilesAvail:
			v = space.AvailableFiles
		case nfs4AttrFilesFree:
			v = space.FreeFiles
		case nfs4AttrFilesTotal:
			v = space.TotalFiles
		case nfs4AttrMaxFileSize:
			v = uint64(backendMaxFile)
		case nfs4AttrMaxLink:
			v = uint32(backendMaxLink)
		case nfs4AttrMaxName:
			v = uint32(PathNameMax)
		case nfs4AttrMaxRead:
			v = uint64(nfs4MaxRead)
		case nfs4AttrMaxWrite:
			v = uint64(nfs4MaxWrite)
		case nfs4AttrMode:
			v = a.Mode & 07777
		case nfs4AttrNumLinks:
			v = a.Nlink
		case nfs4AttrOwner:
			v = strconv.FormatUint(uint64(a.UID), 10)
		case nfs4AttrOwnerGroup:
			v = strconv.FormatUint(uint64(a.GID), 10)
		case nfs4AttrRawDev:
			v = a.Rdev
		case nfs4AttrSpaceAvail:
			v = space.AvailableSize
		case nfs4AttrSpaceFree:
			v = space.FreeSize
		case nfs4AttrSpaceTotal:
			v = space.TotalSize
		case nfs4AttrTimeAccess:
			v = nfs4Time{a.Atime.Unix(), uint32(a.Atime.Nanosecond())}
		case nfs4AttrTimeModify:
			v = nfs4Time{a.Mtime.Unix(), uint32(a.Mtime.Nanosecond())}
		case nfs4AttrTimeMetadata:
			v = nfs4Time{a.Ctime.Unix(), uint32(a.Ctime.Nanosecond())}
		case nfs4AttrTimeDelta:
			v = nfs4Time{0, 1}
		default:
			continue
		}
		if err := xdrPut(&vals, v); err != nil {
			return nfs4FAttr{}, nfs4ErrServerFault
		}
		out.Mask.set(id)
	}
	out.Vals = vals.Bytes()
	return out, nfs4OK
}

// nfs4LockerError is the status for a locker's error: what a Backend's locker
// says, else as before.
func nfs4LockerError(err error) nfs4Status {
	var e *NFSStatusError
	if errors.As(err, &e) {
		return nfs4StatusFromNFS3(e.NFSStatus)
	}
	return nfs4LockerStatus(err)
}
