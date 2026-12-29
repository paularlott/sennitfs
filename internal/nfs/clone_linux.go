package nfs

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"

	"github.com/paularlott/sennit/internal/tree"
)

// A user of a mount has it copy a folder by ioctls on what they have open, so
// that the kernel has checked that they can get there, from any container:
//
//   - cloneTarget, on a file they have just made in the folder copied to, gives
//     a word for that folder. So it can't be one that is mounted read-only for
//     them. For a dry run it can be the folder itself.
//   - cloneStart, on the folder to copy, begins it.
//   - cloneNext, on the same, waits for some of the answer. If the folder is
//     closed before the end, as when the program is killed, it is stopped.
//
// What they may do with each file below is checked by package tree. The kernel
// says who asks.
const (
	cloneSize   = 16376 // of what goes each way, nearly the most there can be
	cloneTarget = 3<<30 | cloneSize<<16 | 'S'<<8 | 0xc1
	cloneStart  = 3<<30 | cloneSize<<16 | 'S'<<8 | 0xc2
	cloneNext   = 3<<30 | cloneSize<<16 | 'S'<<8 | 0xc3
	cloneHead   = 8 // the length, and whether that was the end
)

type target struct {
	ino   uint64
	write bool
	uid   uint32
}

// theirs are the jobs of a user who isn't root.
type theirs struct {
	n     int           // with those that ended, until the folder is closed
	slots chan struct{} // of those at once
}

const (
	mostJobs = 8       // of a user
	mostOut  = 8 << 20 // bytes of the answer that wait to be read
)

// job is a copy going on.
type job struct {
	cancel context.CancelFunc
	user   *theirs // nil for root
	mu     sync.Mutex
	out    []byte
	missed int // lines
	end    bool
	more   chan struct{} // there is some
}

func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// tell adds a line to the answer. The copy never waits for it to be read:
// whoever asked could stop it then for as long as they like, between looking at
// a file and copying it.
func (j *job) tell(l cloneLine) {
	b, _ := json.Marshal(l)
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.out) > mostOut && !l.last() {
		j.missed++
		return
	}
	j.out = append(append(j.out, b...), '\n')
	wake(j.more)
}

// next fills b, and says whether it was the end.
func (j *job) next(b []byte) (int, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := copy(b, j.out)
	if j.out = j.out[n:]; len(j.out) == 0 {
		j.out = nil
	}
	return n, j.end && len(j.out) == 0
}

// stop ends what was begun by a handle that is closed.
func (m *Mount) stop(h *handle) {
	h.mu.Lock()
	j, w := h.job, h.word
	h.job, h.word = nil, ""
	h.mu.Unlock()
	if j == nil && w == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.targets, w)
	if j != nil {
		j.cancel()
		if j.user != nil {
			j.user.n--
		}
	}
}

func (m *Mount) Ioctl(cancel <-chan struct{}, in *fuse.IoctlIn, req []byte, out *fuse.IoctlOut, ans []byte) fuse.Status {
	h := m.handle(in.Fh)
	if h == nil || m.other == nil || in.Flags&(fuse.IOCTL_COMPAT|fuse.IOCTL_UNRESTRICTED) != 0 ||
		in.Cmd != cloneTarget && in.Cmd != cloneStart && in.Cmd != cloneNext {
		return fuse.Status(syscall.ENOTTY)
	}
	if len(ans) != cloneSize || len(req) != cloneSize {
		return fuse.EINVAL
	}
	clear(ans) // it was used for others' answers before
	dir := in.Flags&fuse.IOCTL_DIR != 0
	switch in.Cmd {
	case cloneTarget:
		t := target{ino: h.ino, uid: in.Uid}
		if !dir {
			if t.ino, t.write = h.made, true; t.ino == 0 {
				return fuse.EINVAL
			}
		}
		word := rand.Text()
		h.mu.Lock()
		was := h.word
		h.word = word
		h.mu.Unlock()
		m.mu.Lock()
		delete(m.targets, was)
		m.targets[word] = t
		m.mu.Unlock()
		copy(ans, word)
		return fuse.OK
	case cloneStart:
		if !dir {
			return fuse.ENOTDIR
		}
		var r cloneRequest
		n := binary.LittleEndian.Uint32(req)
		if n > cloneSize-cloneHead || json.Unmarshal(req[cloneHead:cloneHead+n], &r) != nil {
			return fuse.EINVAL
		}
		return m.clone(h, &in.Caller, &r)
	}
	h.mu.Lock()
	j := h.job
	h.mu.Unlock()
	if j == nil {
		return fuse.EINVAL
	}
	late := time.NewTimer(500 * time.Millisecond)
	defer late.Stop()
	for {
		n, end := j.next(ans[cloneHead:])
		binary.LittleEndian.PutUint32(ans, uint32(n))
		if end {
			ans[4] = 1
		}
		if n > 0 || end {
			return fuse.OK
		}
		select {
		case <-j.more:
		case <-late.C:
			return fuse.OK
		case <-cancel:
			return fuse.EINTR
		}
	}
}

func (m *Mount) clone(h *handle, who *fuse.Caller, r *cloneRequest) fuse.Status {
	m.mu.Lock()
	t, ok := m.targets[r.Target]
	m.mu.Unlock()
	if !ok || t.uid != who.Uid || !t.write && !r.DryRun || len(r.Names) > 0 && !r.DryRun {
		return fuse.EPERM
	}
	o := tree.Options{UID: r.UID, GID: r.GID, Delete: r.Delete, All: r.All, DryRun: r.DryRun, As: user(who)}
	if !o.As.Asks(r.UID, r.GID) {
		return fuse.EPERM
	}
	for _, p := range r.Exclude {
		if o.Exclude.Exclude(p) != nil {
			return fuse.EINVAL
		}
	}
	covered := m.covered(who, h.ino, t.ino, o.Exclude)
	ctx, cancel := context.WithCancel(m.ctx)
	j := &job{cancel: cancel, more: make(chan struct{}, 1)}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.job != nil {
		cancel()
		return fuse.EBUSY
	}
	if o.As != nil {
		m.mu.Lock()
		if j.user = m.theirs[who.Uid]; j.user == nil {
			j.user = &theirs{slots: make(chan struct{}, 2)}
			m.theirs[who.Uid] = j.user
		}
		if j.user.n >= mostJobs {
			m.mu.Unlock()
			cancel()
			return fuse.EAGAIN
		}
		j.user.n++
		m.mu.Unlock()
	}
	h.job = j
	if r.Tell {
		o.Say = func(what, path string) { j.tell(cloneLine{What: what, Path: path}) }
	}
	o.Failed = func(path, why string) { j.tell(cloneLine{Path: path, Why: why}) }
	from := h.ino
	m.wg.Go(func() {
		defer cancel()
		var res *tree.Result
		err := covered
		if err == nil {
			res, err = m.copy(ctx, j, from, t.ino, r.Names, o)
		}
		l := cloneLine{Result: res, End: true}
		if err != nil {
			l.Error = err.Error()
		}
		j.mu.Lock()
		l.Missed = j.missed
		j.mu.Unlock()
		j.tell(l)
		j.mu.Lock()
		j.end = true
		j.mu.Unlock()
		wake(j.more)
		if res != nil {
			m.log.Info("cloned", "uid", who.Uid, "from", from, "to", t.ino, "files", res.Files, "deleted", res.Deleted, "failed", res.Failed, "error", err)
		}
	})
	return fuse.OK
}

func (m *Mount) copy(ctx context.Context, j *job, from, to uint64, names []string, o tree.Options) (res *tree.Result, err error) {
	defer func() {
		if x := recover(); x != nil { // the mount is to go on for the others
			m.log.Error("cloning failed", "panic", x, "stack", string(debug.Stack()))
			err = errors.New("an internal error, which the mount has logged")
		}
	}()
	slots := []chan struct{}{m.roots}
	if j.user != nil {
		slots = []chan struct{}{j.user.slots, m.jobs}
	}
	for _, c := range slots {
		select {
		case c <- struct{}{}:
			defer func() { <-c }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if from == rootIno || to == rootIno {
		return nil, errors.New("all buckets together can't be copied, or copied to")
	}
	// What was written, made or set here just now is to count. Some of it,
	// such as the owner of a new file, may be known here only.
	unsaved := errors.Join(m.data.flushAll(), m.c.SettleAll(ctx))
	if unsaved != nil { // it may be another's, elsewhere
		m.log.Warn("before cloning, not everything written could be saved", "error", unsaved)
	}
	c := m.other()
	defer c.Close()
	res, err = tree.Inside(ctx, c, from, to, names, o)
	if unsaved != nil && res != nil {
		res.Failed++
		o.Failed("some file", "what was written to it before can't be saved, so if it is one of these the copy lacks that")
	}
	for range 100 { // the user is to see all of it at once
		m.mu.Lock()
		told := !m.telling && len(m.tell) == 0
		m.mu.Unlock()
		if told {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return res, err
}

// user returns who asks, or nil if it is one who may do everything: with those
// capabilities, and not only in a user namespace of its own.
func user(c *fuse.Caller) *tree.Who {
	w := &tree.Who{UID: c.Uid, GID: c.Gid}
	if c.Pid == 0 {
		return w // it isn't seen from here
	}
	at := fmt.Sprintf("/proc/%d/", c.Pid)
	b, err := os.ReadFile(at + "status")
	if err != nil {
		return w
	}
	var caps uint64
	for l := range strings.Lines(string(b)) {
		name, v, _ := strings.Cut(l, ":")
		switch name {
		case "Groups":
			for g := range strings.FieldsSeq(v) {
				if n, err := strconv.ParseUint(g, 10, 32); err == nil {
					w.Groups = append(w.Groups, uint32(n))
				}
			}
		case "CapEff":
			caps, _ = strconv.ParseUint(strings.TrimSpace(v), 16, 64)
		}
	}
	const need = 1<<unix.CAP_CHOWN | 1<<unix.CAP_DAC_OVERRIDE | 1<<unix.CAP_FOWNER
	theirs, err := os.Readlink(at + "ns/user")
	ours, err2 := os.Readlink("/proc/self/ns/user")
	if caps&need == need && err == nil && err2 == nil && theirs == ours {
		return nil
	}
	return w
}

// covered fails if for who asks something is mounted over a part of one of the
// folders. They would get at what that hides, or write where it is read-only:
// here nobody knows of it. What is excluded doesn't count.
func (m *Mount) covered(who *fuse.Caller, from, to uint64, leave tree.Filter) error {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", who.Pid))
	if who.Pid == 0 || err != nil {
		return errors.New("the mount can't see what else is mounted for this program")
	}
	m.mu.Lock()
	dev := m.dev
	m.mu.Unlock()
	ours, over, err := mountsIn(string(b), dev)
	if err != nil {
		return err
	}
	for n, ino := range []uint64{from, to} {
		if ino == rootIno {
			continue // refused later
		}
		at := ""
		for i := ino; i != m.root && i != rootIno; {
			x, err := m.c.Inode(m.ctx, i)
			if err != nil {
				return err
			}
			if x.Parent == 0 { // a bucket
				l, err := m.c.Buckets(m.ctx)
				if err != nil {
					return err
				}
				for _, b := range l {
					if b.Root == i {
						at = "/" + b.Name + at
					}
				}
				break
			}
			if at = "/" + x.Name + at; len(at) > 1<<16 {
				return errors.New("it is too deep")
			}
			i = x.Parent
		}
		// Only what is below the caller's root is listed, which they can change
		// with the folder open, or they have it from elsewhere. So a mount that
		// has the folder must be in the list: what is mounted in it is then too.
		if !slices.ContainsFunc(ours, func(x mounted) bool {
			return below(at, x.root) && (n == 0 || x.write) && !slices.ContainsFunc(x.over, func(o string) bool { return below(at, o) })
		}) {
			return errors.New("the folders aren't in what is mounted for this program")
		}
		for _, o := range over {
			rest, ok := strings.CutPrefix(o, strings.TrimSuffix(at, "/")+"/")
			if !ok || rest == "" {
				continue
			}
			left := false
			for n := range len(rest) + 1 {
				if n == len(rest) || rest[n] == '/' {
					left = left || leave.Out(rest[:n], true) || n == len(rest) && leave.Out(rest, false)
				}
			}
			if !left {
				return fmt.Errorf("something else is mounted at %s in one of the folders: leave it out with --exclude /%s", rest, rest)
			}
		}
	}
	return nil
}

// below says whether a path is another or in it.
func below(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// mounted is a mount of ours in someone's list.
type mounted struct {
	root  string // the part of the file system that it shows
	write bool
	over  []string // where in the file system something is mounted over it
}

// mountsIn finds in a mountinfo the mounts of the file system dev, and where in
// it others are mounted.
func mountsIn(info, dev string) (ours []mounted, l []string, err error) {
	type mount struct {
		parent, dev, root, at string
		write                 bool
	}
	all := map[string]mount{}
	for line := range strings.Lines(info) {
		f := strings.Fields(line)
		if len(f) < 6 {
			return nil, nil, errors.New("what is mounted can't be read")
		}
		all[f[0]] = mount{f[1], f[2], Unescape(f[3]), Unescape(f[4]), slices.Contains(strings.Split(f[5], ","), "rw")}
	}
	if dev == "" || len(all) == 0 {
		return nil, nil, errors.New("what is mounted isn't known")
	}
	in := map[string][]string{} // by the mount's number
	for _, x := range all {
		p, ok := all[x.parent]
		if !ok {
			if x.at != "/" {
				return nil, nil, errors.New("what is mounted can't be told from here")
			}
			continue
		}
		if p.dev != dev {
			continue
		}
		rest, ok := strings.CutPrefix(x.at+"/", strings.TrimSuffix(p.at, "/")+"/")
		if !ok {
			return nil, nil, errors.New("what is mounted can't be told from here")
		}
		o := filepath.Join(p.root, rest)
		l, in[x.parent] = append(l, o), append(in[x.parent], o)
	}
	for id, x := range all {
		if x.dev == dev {
			ours = append(ours, mounted{x.root, x.write, in[id]})
		}
	}
	return ours, l, nil
}

// ---- who asks

func ioctl(f *os.File, cmd uintptr, b *[cloneSize]byte) error {
	for {
		_, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), cmd, uintptr(unsafe.Pointer(b)))
		if e == 0 {
			return nil
		} else if e != unix.EINTR || cmd == cloneNext {
			return e
		}
	}
}

// Clone has the mount copy a folder to another of the same mount, which is made
// if it isn't there. The mount checks what this user may do.
func Clone(ctx context.Context, from, to string, o CloneOptions) (*tree.Result, error) {
	src, err := os.OpenFile(from, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	r := cloneRequest{CloneOptions: o, Tell: o.Say != nil}
	if to, err = filepath.Abs(to); err != nil {
		return nil, err
	}
	var made []string // to be taken away again if it doesn't begin
	for at := to; ; at = filepath.Dir(at) {
		if _, err := os.Stat(at); err == nil {
			to = at
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		made = append(made, at)
		r.Names = append([]string{filepath.Base(at)}, r.Names...)
	}
	var there *os.File
	if o.DryRun {
		there, err = os.OpenFile(to, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	} else {
		if len(made) > 0 {
			to = made[0]
			err = os.MkdirAll(to, 0777)
			r.Names = nil
		}
		if err == nil {
			there, err = os.OpenFile(filepath.Join(to, ".sennit-clone-"+rand.Text()), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		}
	}
	began := false
	defer func() {
		if !began && !o.DryRun { // those that are empty
			for _, d := range made {
				os.Remove(d)
			}
		}
	}()
	if err != nil {
		return nil, err
	}
	var b [cloneSize]byte
	defer there.Close() // the word counts until then
	err = ioctl(there, cloneTarget, &b)
	if !o.DryRun {
		err = errors.Join(err, os.Remove(there.Name()))
	}
	if errors.Is(err, unix.ENOTTY) {
		return nil, fmt.Errorf("the mount %s is in can't do this: it has to be a Sennit mount that was started with this version or a newer one", to)
	} else if err != nil {
		return nil, fmt.Errorf("%s: %w", to, err)
	}
	r.Target = strings.TrimRight(string(b[:64]), "\x00")
	q, err := json.Marshal(&r)
	if err != nil {
		return nil, err
	}
	if len(q) > cloneSize-cloneHead {
		return nil, errors.New("too many excludes for one copy")
	}
	b = [cloneSize]byte{}
	binary.LittleEndian.PutUint32(b[:], uint32(len(q)))
	copy(b[cloneHead:], q)
	if err := ioctl(src, cloneStart, &b); errors.Is(err, unix.EPERM) {
		return nil, errors.New("not allowed: both folders have to be in the same mount, and only root can give files to others with --chown")
	} else if err != nil {
		return nil, fmt.Errorf("%s: %w", from, err)
	}
	began = true
	var left []byte
	for {
		if err := ctx.Err(); err != nil {
			return nil, err // closing src stops it
		}
		if err := ioctl(src, cloneNext, &b); errors.Is(err, unix.EINTR) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("the mount: %w", err)
		}
		n := binary.LittleEndian.Uint32(b[:])
		left = append(left, b[cloneHead:cloneHead+min(n, cloneSize-cloneHead)]...)
		for {
			i := strings.IndexByte(string(left), '\n')
			if i < 0 {
				break
			}
			var l cloneLine
			if err := json.Unmarshal(left[:i], &l); err != nil {
				return nil, err
			}
			left = left[i+1:]
			if l.Missed > 0 && o.Failed != nil {
				o.Failed(fmt.Sprintf("%d lines", l.Missed), "not shown, as they weren't read in time")
			}
			switch {
			case l.Error != "":
				began = l.Result != nil
				return l.Result, errors.New(l.Error)
			case l.Result != nil:
				return l.Result, nil
			case l.Why != "":
				if o.Failed != nil {
					o.Failed(l.Path, l.Why)
				}
			case o.Say != nil:
				o.Say(l.What, l.Path)
			}
		}
		if b[4] == 1 {
			return nil, errors.New("the mount ended it")
		}
	}
}
