package nfs

import (
	"bytes"
	"context"
	"io"

	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// call3 is one NFSv3 call to a Backend. What is put in out follows the status.
type call3 struct {
	ctx  context.Context
	b    Backend
	cred *Cred
	in   io.Reader
	out  bytes.Buffer
}

func inval(err error) error { return &NFSStatusError{NFSStatusInval, err} }

func (c *call3) args(v any) error {
	if err := xdrRead(c.in, v); err != nil {
		return inval(err)
	}
	return nil
}

func (c *call3) handle() (uint64, error) {
	h, err := xdrReadOpaque(c.in)
	if err != nil {
		return 0, inval(err)
	}
	return c.b.FromHandle(h)
}

// dirOp reads a folder's handle and a name in it.
func (c *call3) dirOp() (uint64, string, error) {
	var a DirOpArg
	if err := c.args(&a); err != nil {
		return 0, "", err
	}
	if len(a.Filename) > PathNameMax {
		return 0, "", &NFSStatusError{NFSStatusNameTooLong, nil}
	}
	dir, err := c.b.FromHandle(a.Handle)
	return dir, string(a.Filename), err
}

func (c *call3) put(v ...any) {
	for _, x := range v {
		_ = xdr.Write(&c.out, x) // to memory
	}
}

// attr puts a post_op_attr, none for nil.
func (c *call3) attr(a *Attr) {
	if a == nil {
		c.put(false)
		return
	}
	c.put(true, *a.v3())
}

// wcc puts a wcc_data. There are never attributes from before the operation: a
// client takes them to mean that nobody else made a change, which isn't known,
// and would then miss what was changed through another server.
func (c *call3) wcc(a *Attr) {
	c.put(false)
	c.attr(a)
}

func (c *call3) after(ino uint64) *Attr {
	a, _ := c.b.GetAttr(c.ctx, ino)
	return a
}

func (c *call3) made(dir uint64, m *Made) {
	c.put(true, c.b.Handle(m.Attr.Ino))
	c.attr(m.Attr)
	c.wcc(c.after(dir))
}

var backendHandlers = map[NFSProcedure]HandleFunc{}

func init() {
	for proc, fn := range map[NFSProcedure]func(*call3) error{
		NFSProcedureGetAttr:     (*call3).getAttr,
		NFSProcedureSetAttr:     (*call3).setAttr,
		NFSProcedureLookup:      (*call3).lookup,
		NFSProcedureAccess:      (*call3).access,
		NFSProcedureReadlink:    (*call3).readLink,
		NFSProcedureRead:        (*call3).read,
		NFSProcedureWrite:       (*call3).write,
		NFSProcedureCreate:      (*call3).create,
		NFSProcedureMkDir:       (*call3).mkdir,
		NFSProcedureSymlink:     (*call3).symlink,
		NFSProcedureMkNod:       (*call3).mknod,
		NFSProcedureRemove:      func(c *call3) error { return c.remove(RemoveFile) },
		NFSProcedureRmDir:       func(c *call3) error { return c.remove(RemoveDir) },
		NFSProcedureRename:      (*call3).rename,
		NFSProcedureLink:        (*call3).link,
		NFSProcedureReadDir:     func(c *call3) error { return c.readDir(false) },
		NFSProcedureReadDirPlus: func(c *call3) error { return c.readDir(true) },
		NFSProcedureFSStat:      (*call3).fsStat,
		NFSProcedureFSInfo:      (*call3).fsInfo,
		NFSProcedurePathConf:    (*call3).pathConf,
		NFSProcedureCommit:      (*call3).commit,
	} {
		backendHandlers[proc] = func(ctx context.Context, w *response, _ Handler) error {
			c := &call3{ctx: ctx, b: w.Server.Backend, cred: w.cred(), in: w.req.Body}
			var head [4]byte
			c.out.Write(head[:])
			if err := fn(c); err != nil {
				Log.Debugf("nfs3 %s: %v", proc, err)
				c.out.Reset()
				c.put(backendStatus(err))
				c.out.Write(make([]byte, nfs3FailBody(proc)))
			}
			return w.Write(c.out.Bytes())
		}
	}
}

func (c *call3) getAttr() error {
	ino, err := c.handle()
	if err != nil {
		return err
	}
	a, err := c.b.GetAttr(c.ctx, ino)
	if err != nil {
		return err
	}
	c.put(*a.v3())
	return nil
}

func (c *call3) setAttr() error {
	ino, err := c.handle()
	if err != nil {
		return err
	}
	set, err := ReadSetFileAttributes(c.in)
	if err != nil {
		return inval(err)
	}
	r := &SetRequest{SetFileAttributes: *set}
	guard, err := xdr.ReadUint32(c.in)
	if err != nil {
		return inval(err)
	}
	if guard != 0 {
		r.Guard = &FileTime{}
		if err := c.args(r.Guard); err != nil {
			return err
		}
	}
	a, err := c.b.SetAttr(c.ctx, c.cred, ino, r)
	if err != nil {
		return err
	}
	c.wcc(a)
	return nil
}

func (c *call3) lookup() error {
	dir, name, err := c.dirOp()
	if err != nil {
		return err
	}
	var a *Attr
	if name == "." {
		a, err = c.b.GetAttr(c.ctx, dir)
	} else {
		a, err = c.b.Lookup(c.ctx, c.cred, dir, name)
	}
	if err != nil {
		return err
	}
	c.put(c.b.Handle(a.Ino))
	c.attr(a)
	c.attr(nil) // the folder's would take another question
	return nil
}

func (c *call3) access() error {
	ino, err := c.handle()
	if err != nil {
		return err
	}
	var want uint32
	if err := c.args(&want); err != nil {
		return err
	}
	a, err := c.b.GetAttr(c.ctx, ino)
	if err != nil {
		return err
	}
	c.attr(a)
	c.put(want & a.Access(c.cred))
	return nil
}

func (c *call3) readLink() error {
	ino, err := c.handle()
	if err != nil {
		return err
	}
	a, err := c.b.GetAttr(c.ctx, ino)
	if err != nil {
		return err
	}
	if a.Type != FileTypeLink {
		return inval(nil)
	}
	c.attr(a)
	c.put(a.Target)
	return nil
}

func (c *call3) read() error {
	var r nfsReadArgs
	if err := c.args(&r); err != nil {
		return err
	}
	ino, err := c.b.FromHandle(r.Handle)
	if err != nil {
		return err
	}
	p := make([]byte, min(r.Count, maxTransfer))
	n, eof, a, err := c.b.Read(c.ctx, c.cred, ino, p, r.Offset)
	if err != nil {
		return err
	}
	c.out.Grow(n + 256)
	c.attr(a)
	c.put(uint32(n), eof, p[:n])
	return nil
}

func (c *call3) write() error {
	var r writeArgs
	if err := c.args(&r); err != nil {
		return err
	}
	if r.How > uint32(fileSync) {
		return inval(nil)
	}
	ino, err := c.b.FromHandle(r.Handle)
	if err != nil {
		return err
	}
	data := r.Data[:min(len(r.Data), int(r.Count))]
	how := writeStability(r.How)
	if how != unstable {
		how = fileSync
	}
	a, verf, err := c.b.Write(c.ctx, &WriteRequest{Cred: c.cred, Ino: ino, Off: r.Offset, Data: data, Stable: how != unstable, Epoch: c.b.Epoch()})
	if err != nil {
		return err
	}
	c.wcc(a)
	c.put(uint32(len(data)), how, verf)
	return nil
}

func (c *call3) commit() error {
	ino, err := c.handle()
	if err != nil {
		return err
	}
	verf, err := c.b.Commit(c.ctx, ino)
	if err != nil {
		return err
	}
	a, err := c.b.GetAttr(c.ctx, ino)
	if err != nil {
		return err // a file removed meanwhile, above all
	}
	c.wcc(a)
	c.put(verf)
	return nil
}

func (c *call3) create() error {
	dir, name, err := c.dirOp()
	if err != nil {
		return err
	}
	how, err := xdr.ReadUint32(c.in)
	if err != nil {
		return inval(err)
	}
	r := &CreateRequest{}
	switch how {
	case createModeUnchecked, createModeGuarded:
		if how == createModeGuarded {
			r.How = Guarded
		}
		set, err := ReadSetFileAttributes(c.in)
		if err != nil {
			return inval(err)
		}
		r.Set = *set
	case createModeExclusive:
		r.How = Exclusive
		if err := c.args(&r.Verifier); err != nil {
			return err
		}
	default:
		return inval(nil)
	}
	m, err := c.b.Create(c.ctx, c.cred, dir, name, r)
	if err != nil {
		return err
	}
	if m.Attr.Type != FileTypeRegular {
		return &NFSStatusError{NFSStatusExist, nil}
	}
	c.made(dir, m)
	return nil
}

func (c *call3) mkdir() error {
	dir, name, err := c.dirOp()
	if err != nil {
		return err
	}
	set, err := ReadSetFileAttributes(c.in)
	if err != nil {
		return inval(err)
	}
	m, err := c.b.Mkdir(c.ctx, c.cred, dir, name, set)
	if err != nil {
		return err
	}
	c.made(dir, m)
	return nil
}

func (c *call3) symlink() error {
	dir, name, err := c.dirOp()
	if err != nil {
		return err
	}
	set, err := ReadSetFileAttributes(c.in)
	if err != nil {
		return inval(err)
	}
	target, err := xdrReadOpaque(c.in)
	if err != nil {
		return inval(err)
	}
	m, err := c.b.Symlink(c.ctx, c.cred, dir, name, string(target), set)
	if err != nil {
		return err
	}
	c.made(dir, m)
	return nil
}

func (c *call3) mknod() error {
	dir, name, err := c.dirOp()
	if err != nil {
		return err
	}
	t, err := xdr.ReadUint32(c.in)
	if err != nil {
		return inval(err)
	}
	switch FileType(t) {
	case FileTypeCharacter, FileTypeBlock, FileTypeSocket, FileTypeFIFO:
	default:
		return &NFSStatusError{NFSStatusBadType, nil}
	}
	set, err := ReadSetFileAttributes(c.in)
	if err != nil {
		return inval(err)
	}
	var rdev [2]uint32
	if t := FileType(t); t == FileTypeCharacter || t == FileTypeBlock {
		if err := c.args(&rdev); err != nil {
			return err
		}
	}
	m, err := c.b.Mknod(c.ctx, c.cred, dir, name, FileType(t), rdev, set)
	if err != nil {
		return err
	}
	c.made(dir, m)
	return nil
}

func (c *call3) link() error {
	ino, err := c.handle()
	if err != nil {
		return err
	}
	dir, name, err := c.dirOp()
	if err != nil {
		return err
	}
	m, err := c.b.Link(c.ctx, c.cred, ino, dir, name)
	if err != nil {
		return err
	}
	c.attr(m.Attr)
	c.wcc(c.after(dir))
	return nil
}

func (c *call3) remove(kind RemoveKind) error {
	dir, name, err := c.dirOp()
	if err != nil {
		return err
	}
	if err := c.b.Remove(c.ctx, c.cred, dir, name, kind); err != nil {
		return err
	}
	c.wcc(c.after(dir))
	return nil
}

func (c *call3) rename() error {
	fromDir, from, err := c.dirOp()
	if err != nil {
		return err
	}
	toDir, to, err := c.dirOp()
	if err != nil {
		return err
	}
	if _, err := c.b.Rename(c.ctx, c.cred, fromDir, from, toDir, to); err != nil {
		return err
	}
	a := c.after(fromDir)
	c.wcc(a)
	if toDir != fromDir {
		a = c.after(toDir)
	}
	c.wcc(a)
	return nil
}

// Cookies of the entries every folder has.
const (
	cookieDot    = 1
	cookieDotDot = 2
)

func (c *call3) readDir(plus bool) error {
	var a struct {
		Handle []byte
		Cookie uint64
		Verf   uint64
		Count  uint32
	}
	if err := c.args(&a); err != nil {
		return err
	}
	limit := int(a.Count)
	if plus { // that was dircount; maxcount is what counts
		var most uint32
		if err := c.args(&most); err != nil {
			return err
		}
		limit = int(most)
	}
	limit = min(limit, maxTransfer)
	dir, err := c.b.FromHandle(a.Handle)
	if err != nil {
		return err
	}
	self, err := c.b.GetAttr(c.ctx, dir)
	if err != nil {
		return err
	}
	if self.Type != FileTypeDirectory {
		return &NFSStatusError{NFSStatusNotDir, nil}
	}
	size := 24 // of an entry with an empty name
	if plus {
		size += 4 + 84 + 8 + len(c.b.Handle(dir))
	}
	after := a.Cookie
	if after <= cookieDotDot {
		after = 0
	}
	list, eof, err := c.b.ReadDir(c.ctx, c.cred, dir, after, limit/(size+8)+1)
	if err != nil {
		return err
	}
	if a.Cookie < cookieDotDot {
		dots := []DirEntry{{".", cookieDot, self}, {"..", cookieDotDot, &Attr{Ino: self.Parent}}}
		list = append(dots[a.Cookie:], list...)
	}

	c.attr(self)
	c.put(uint64(0)) // cookies are good for ever: no verifier
	left := limit - c.out.Len() - 8
	for n, e := range list {
		if left -= size + (len(e.Name)+3)&^3; left < 0 {
			if n == 0 {
				return &NFSStatusError{NFSStatusTooSmall, nil}
			}
			eof = false
			break
		}
		c.put(true, e.Attr.Ino, e.Name, e.Cookie)
		if !plus {
			continue
		}
		if e.Cookie == cookieDotDot { // only its number is known
			c.put(false, false)
			continue
		}
		c.attr(e.Attr)
		c.put(true, c.b.Handle(e.Attr.Ino))
	}
	c.put(false, eof)
	return nil
}

func (c *call3) fsStat() error {
	ino, err := c.handle()
	if err != nil {
		return err
	}
	s, err := c.b.FSStat(c.ctx, ino)
	if err != nil {
		return err
	}
	c.attr(nil)
	c.put(s.TotalSize, s.FreeSize, s.AvailableSize, s.TotalFiles, s.FreeFiles, s.AvailableFiles, uint32(0))
	return nil
}

func (c *call3) fsInfo() error {
	if _, err := c.handle(); err != nil {
		return err
	}
	c.attr(nil)
	const m = uint32(maxTransfer)
	c.put(m, m, uint32(4096), m, m, uint32(4096), uint32(64<<10), uint64(backendMaxFile), FileTime{0, 1},
		uint32(FSInfoPropertyLink|FSInfoPropertySymlink|FSInfoPropertyHomogeneous|FSInfoPropertyCanSetTime))
	return nil
}

func (c *call3) pathConf() error {
	if _, err := c.handle(); err != nil {
		return err
	}
	c.attr(nil)
	c.put(uint32(backendMaxLink), uint32(PathNameMax), true, true, false, true)
	return nil
}
