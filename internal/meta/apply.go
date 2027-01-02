package meta

import (
	"fmt"
	"slices"
	"strings"

	"github.com/paularlott/sennitfs/internal/version"
)

type handler func(t *tx, body []byte) (any, *Error)

func op[T any](fn func(*tx, *T) (any, *Error)) handler {
	return func(t *tx, body []byte) (any, *Error) {
		var r T
		if err := unmarshal(body, &r); err != nil {
			return nil, errf(Invalid, "request: %v", err)
		}
		return fn(t, &r)
	}
}

// ops is every operation. fromMaster marks those only the active master may
// ask for.
var ops = map[string]struct {
	run        handler
	fromMaster bool
}{
	"init":              {op(doInit), true},
	"timing":            {op(setTiming), true},
	"level":             {op(setLevel), true},
	"bucket-create":     {op(createBucket), false},
	"bucket-update":     {op(updateBucket), false},
	"bucket-delete":     {op(deleteBucket), false},
	"make":              {op(makeEntry), false},
	"link":              {op(linkFile), false},
	"inos":              {op(inos), false},
	"hold":              {op(hold), false},
	"journal-open":      {op(openJournal), false},
	"journal-close":     {op(closeJournal), false},
	"journal-seal":      {op(sealJournal), true},
	"journal-taken":     {op(journalTaken), true},
	"setattr":           {op(setAttr), false},
	"patch":             {op(patch), false},
	"truncate":          {op(truncate), false},
	"fold":              {op(fold), false},
	"build":             {op(build), false},
	"discard":           {op(discard), false},
	"put-object":        {op(putObject), false},
	"remove":            {op(remove), false},
	"remove-many":       {op(removeMany), false},
	"remove-tree":       {op(removeTree), false},
	"trees-drop":        {op(dropTrees), true},
	"remove-object":     {op(removeObject), false},
	"mark-object":       {op(markObject), false},
	"versions-drop":     {op(dropVersions), false},
	"bucket-objects":    {op(setObjects), false},
	"bucket-lifecycle":  {op(setLifecycle), false},
	"bucket-policy":     {op(setPolicy), false},
	"rename":            {op(rename), false},
	"copy-pieces":       {op(copyPieces), false},
	"copy":              {op(copyItems), false},
	"clone":             {op(clone), false},
	"promote":           {op(promote), false},
	"fill":              {op(fill), true},
	"snapshot-rules":    {op(setSnapshots), false},
	"snapshot":          {op(takeSnapshot), false},
	"snapshot-delete":   {op(deleteSnapshot), false},
	"snapshots-drop":    {op(dropSnapshots), true},
	"upload-start":      {op(startUpload), false},
	"upload-part":       {op(putPart), false},
	"upload-end":        {op(endUpload), false},
	"session-open":      {op(openSession), false},
	"session-renew":     {op(renewSession), false},
	"session-end":       {op(endSession), false},
	"lock":              {op(takeLock), false},
	"unlock":            {op(dropLock), false},
	"unlock-all":        {op(dropLocks), false},
	"lock-give":         {op(giveLocks), false},
	"user-put":          {op(putUser), false},
	"user-delete":       {op(deleteUser), false},
	"key-put":           {op(putKey), true},
	"key-revoke":        {op(revokeKey), false},
	"key-renewed":       {op(keyRenewed), true},
	"user-rekey":        {op(userRekey), true},
	"key-allow":         {op(allowKey), false},
	"token-revoke":      {op(revokeToken), false},
	"server-put":        {op(putServer), true},
	"server-drain":      {op(drainServer), false},
	"server-tag":        {op(tagServer), false},
	"maintenance":       {op(setMaintenance), false},
	"server-forget":     {op(forgetServer), true},
	"copies-add":        {op(addCopies), true},
	"copies-lose":       {op(loseCopies), true},
	"condemn":           {op(condemn), true},
	"condemn-unused":    {op(condemnUnused), true},
	"condemn-leftovers": {op(condemnLeftovers), true},
	"deleted":           {op(deleted), true},
	"purge":             {op(purge), true},
	"expire":            {op(expire), true},
	"lifecycle-done":    {op(lifeDone), true},
}

// growing are the operations that take room on the masters' disks for good, or
// lead to it. What is left goes on when they are nearly full: removing,
// sessions, locks, and what the masters do by themselves, as without that there
// would never be room again.
var growing = map[string]bool{
	"bucket-create": true, "make": true, "link": true, "journal-open": true, "patch": true, "fold": true,
	"build": true, "put-object": true, "copy-pieces": true, "copy": true, "clone": true, "promote": true, "snapshot": true,
	"upload-start": true, "upload-part": true, "user-put": true,
}

// Grows says whether an operation can be left while the masters lack room.
func Grows(name string) bool { return growing[name] }

// FromClients says whether an S3, NFS or UI server may ask for an operation.
func FromClients(name string) bool {
	o, ok := ops[name]
	return ok && !o.fromMaster
}

// run applies one command. Everything it writes is in t.dirty.
func (t *tx) run(c *Command) *Reply {
	if i, ok := load[Info](t, key(kInfo)); ok {
		t.info = *i
	}
	if x, ok := load[Timing](t, key(kInfo, []byte("timing"))); ok {
		t.time = *x
	}
	t.now = max(t.info.Now, c.Now)
	t.info.Now = t.now
	t.sess = c.Session

	var s *Session
	var done uint64 // answers that have arrived
	if c.Session != 0 {
		var ok bool
		if s, ok = load[Session](t, key(kSession, be8(c.Session))); !ok {
			return t.refuse(errf(NoSession, "session %d has ended", c.Session))
		}
		if b, ok := t.getNew(key(kAnswer, be8(c.Session), be8(c.Seq))); ok {
			t.again = true
			return unpack[Reply](b) // asked before
		}
		if c.Seq <= s.Done {
			return t.refuse(errf(Internal, "request %d was answered long ago", c.Seq))
		}
		if done = s.Done; c.Done < c.Seq {
			done = max(done, c.Done)
		}
		if c.Seq-done > MaxAnswers {
			return t.refuse(errf(Invalid, "request %d, while an earlier one than %d has no answer", c.Seq, c.Seq-MaxAnswers))
		}
	}

	o, ok := ops[c.Op]
	var rep Reply
	if !ok {
		// No client gets such a thing into the log: see FromClients. Going on without
		// it would make this master's state another than that of the others.
		panic(storeError{fmt.Errorf("the log has %q, which SennitFS %s doesn't know: start a newer one here", c.Op, version.Version)})
	} else if v, err := t.carryOut(o.run, c.Body); err != nil {
		if err.Code == Unfilled || err.Code == Journaled { // it is to be done again
			t.dirty, t.order = map[string][]byte{}, nil
			if i, ok := load[Info](t, key(kInfo)); ok {
				i.Now, t.info = t.now, *i
			}
			t.held = nil
			return t.refuse(err)
		}
		// Nothing it had begun to write stays.
		now := t.now
		t.dirty, t.order = map[string][]byte{}, nil
		if i, ok := load[Info](t, key(kInfo)); ok {
			t.info = *i
		}
		t.info.Now = now
		rep.Err = err
	} else if v != nil {
		rep.Body = Encode(v)
	}
	if s != nil {
		// The session may have changed or ended meanwhile.
		if s, ok = load[Session](t, key(kSession, be8(c.Session))); ok {
			t.save(key(kAnswer, be8(c.Session), be8(c.Seq)), &rep)
			if done > s.Done {
				for q := s.Done + 1; q <= min(done, s.Done+MaxAnswers); q++ { // beyond there are none
					t.del(key(kAnswer, be8(c.Session), be8(q)))
				}
				s.Done = done
				t.save(key(kSession, be8(c.Session)), s)
			}
		}
	}
	t.save(key(kInfo), &t.info)
	return &rep
}

// carryOut runs an operation, unless unfilled folders or journals are in its way.
func (t *tx) carryOut(run handler, body []byte) (v any, err *Error) {
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(interface{ refusal() *Error })
			if !ok {
				panic(p)
			}
			v, err = nil, u.refusal()
		}
	}()
	some := t.info.Unfilled > 0
	if v, err = run(t, body); err == nil && some && !t.filling && !t.snaps {
		if dir := t.inTheWay(); dir != 0 {
			return nil, unfilled{dir}.refusal()
		}
	}
	return v, err
}

func (t *tx) refuse(e *Error) *Reply {
	t.save(key(kInfo), &t.info)
	return &Reply{Err: e}
}

func (t *tx) newIno() uint64 { t.info.NextIno++; return t.info.NextIno }
func (t *tx) newID() uint64  { t.info.NextID++; return t.info.NextID }

func doInit(t *tx, r *Init) (any, *Error) {
	if t.info.ChunkSize != 0 {
		return nil, nil
	}
	if !ValidChunkSize(uint64(r.ChunkSize)) {
		return nil, errf(Invalid, "chunk size %d", r.ChunkSize)
	}
	t.info.ChunkSize = r.ChunkSize
	t.save(key(kInfo, []byte("timing")), &r.Timing)
	return nil, nil
}

// ValidChunkSize says whether files can be cut in it.
func ValidChunkSize(n uint64) bool { return n >= 4096 && n <= 4<<20 && n&(n-1) == 0 }

func setTiming(t *tx, r *SetTiming) (any, *Error) {
	t.save(key(kInfo, []byte("timing")), &r.Timing)
	return nil, nil
}

// SetLevel raises Info.Level.
type SetLevel struct{ Level int }

func setLevel(t *tx, r *SetLevel) (any, *Error) {
	if r.Level > version.Level() {
		panic(storeError{tooOld(r.Level)})
	}
	t.info.Level = max(t.info.Level, r.Level)
	return nil, nil
}

func setMaintenance(t *tx, r *SetMaintenance) (any, *Error) {
	t.info.Maintenance = r.On
	return nil, nil
}

func tooOld(level int) error {
	return fmt.Errorf("this cluster is at version 0.%d, and this is SennitFS %s: start the newer one here", level, version.Version)
}

// ---- buckets

// ValidBucket says whether a bucket can have this name.
func ValidBucket(n string) bool { return validBucket(n) }

func validBucket(n string) bool {
	if len(n) < 3 || len(n) > 63 {
		return false
	}
	for i, c := range []byte(n) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case (c == '-' || c == '.') && i > 0 && i < len(n)-1:
		default:
			return false
		}
	}
	return !strings.Contains(n, "..")
}

const maxQuota = 1 << 60

func createBucket(t *tx, r *CreateBucket) (any, *Error) {
	if t.info.ChunkSize == 0 {
		return nil, errf(Unavailable, "the cluster isn't set up yet")
	}
	if !validBucket(r.Name) {
		return nil, errf(Invalid, "%q can't be the name of a bucket: it takes 3 to 63 lower-case letters, digits, dots and dashes, with a letter or digit at both ends", r.Name)
	}
	if r.Copies == 0 && len(r.Groups) == 0 {
		// As many as fit: one while there is only one machine to have them.
		machines := map[string]bool{}
		for _, s := range (&View{t: t}).Servers() {
			machines[s.Machine] = true
		}
		r.Copies = max(1, min(2, len(machines)))
	}
	if r.WriteCopies < 0 || r.WriteCopies > 9 {
		return nil, errf(Invalid, "%d copies to write", r.WriteCopies)
	}
	where := &Bucket{WriteCopies: r.WriteCopies}
	if err := t.place(where, r.Copies, r.Groups, r.Archive); err != nil {
		return nil, err
	}
	if r.ChunkSize != 0 && !ValidChunkSize(uint64(r.ChunkSize)) {
		return nil, errf(Invalid, "chunk size %d: it has to be a power of 2 from 4096 to 4194304", r.ChunkSize)
	}
	if r.ChunkSize == t.info.ChunkSize {
		r.ChunkSize = 0
	}
	if _, ok := t.bucket(r.Name); ok {
		return nil, errf(Exists, "bucket %s", r.Name)
	}
	if r.Quota > maxQuota {
		return nil, errf(Invalid, "a quota of %d bytes", r.Quota)
	}
	if r.FileMode == 0 {
		r.FileMode = 0644
	}
	if r.DirMode == 0 {
		r.DirMode = 0755
	}
	b := &Bucket{ID: uint32(t.newID()), Name: r.Name, Root: t.newIno(), Copies: where.Copies, Groups: where.Groups, Archive: where.Archive, WriteCopies: r.WriteCopies, Created: t.now,
		FileMode: r.FileMode & 07777, DirMode: r.DirMode & 07777, UID: r.UID, GID: r.GID, ChunkSize: r.ChunkSize, Quota: r.Quota, Posix: r.Posix}
	if r.Lock {
		b.Lock = &LockRule{}
	}
	if r.Lock || r.Versioned {
		b.Versioning = Versioned
	}
	t.in(b.ID)
	t.save(key(kBucket, []byte(b.Name)), b)
	t.put(key(kBucketID, be8(uint64(b.ID))), []byte(b.Name))
	t.changed(&Inode{Ino: b.Root, Bucket: b.ID, Kind: Dir, Mode: b.DirMode, UID: b.UID, GID: b.GID, Mtime: t.now, ChunkSize: b.ChunkSize})
	return b, nil
}

func updateBucket(t *tx, r *UpdateBucket) (any, *Error) {
	b, ok := t.bucket(r.Name)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Name)
	}
	if r.WriteCopies < 0 || r.WriteCopies > 9 {
		return nil, errf(Invalid, "%d copies to write", r.WriteCopies)
	}
	if r.WriteCopies > 0 {
		b.WriteCopies = r.WriteCopies
	}
	if err := t.place(b, r.Copies, r.Groups, r.Archive); err != nil {
		return nil, err
	}
	if r.Quota != nil {
		if *r.Quota > maxQuota {
			return nil, errf(Invalid, "a quota of %d bytes", *r.Quota)
		}
		b.Quota = *r.Quota
	}
	if r.Posix != nil {
		b.Posix = *r.Posix
	}
	t.in(b.ID)
	t.save(key(kBucket, []byte(b.Name)), b)
	return b, nil
}

func deleteBucket(t *tx, r *DeleteBucket) (any, *Error) {
	b, ok := t.bucket(r.Name)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Name)
	}
	if !t.emptyDir(b.Root) {
		return nil, errf(NotEmpty, "bucket %s", r.Name)
	}
	if b.Versioning != Unversioned {
		if n, _ := t.oldCount(b.ID); n > 0 {
			return nil, errf(NotEmpty, "bucket %s has %d older versions and delete markers of objects", r.Name, n)
		}
	}
	if b.Snaps != nil {
		if n := len((&View{t: t}).SnapshotsOf(b.ID)); n > 0 {
			return nil, errf(NotEmpty, "bucket %s has %d snapshots", r.Name, n)
		}
		t.del(key(kSnapDir, be8(b.Root)))
		t.del(key(kInode, be8(b.Snaps.Dir)))
	}
	// Its removed files are purged later. Their chunks still name the bucket,
	// which then asks for no copies.
	var uploads []string
	t.scan(key(kUpload), nil, true, func(k, v []byte) bool {
		var u Upload
		if unmarshal(v, &u) == nil && u.Bucket == b.ID {
			uploads = append(uploads, u.ID)
		}
		return true
	})
	for _, u := range uploads {
		t.endUpload(u)
	}
	t.in(b.ID)
	t.del(key(kBucket, []byte(b.Name)))
	t.del(key(kBucketID, be8(uint64(b.ID))))
	t.del(key(kCount, be8(uint64(b.ID))))
	t.del(lifeKey(b.ID))
	t.del(policyKey(b.ID))
	t.del(key(kInode, be8(b.Root)))
	return nil, nil
}

// ---- names

// ValidName says whether a name can be used in a folder.
func ValidName(n string) bool {
	return n != "" && n != "." && n != ".." && len(n) <= 255 && !strings.ContainsAny(n, "/\x00")
}

// SplitPath splits an S3 key into names; dir is set for one ending in "/".
func SplitPath(p string) (names []string, dir bool, err *Error) {
	if p, dir = strings.CutSuffix(p, "/"); p == "" || len(p) > 1024 {
		return nil, false, errf(Invalid, "path")
	}
	names = strings.Split(p, "/")
	for _, n := range names {
		if !ValidName(n) {
			return nil, false, errf(Invalid, "%q can't be part of a path", n)
		}
	}
	return names, dir, nil
}

// dir returns a folder that things can be put in.
func (t *tx) dir(ino uint64) (*Inode, *Error) {
	i, ok := t.inode(ino)
	if !ok {
		return nil, errf(Stale, "folder %d", ino)
	}
	if i.Kind != Dir {
		return nil, errf(NotDir, "%d", ino)
	}
	return i, nil
}

// file returns a file whose content can be read and changed.
func (t *tx) file(ino uint64) (*Inode, *Error) {
	i, ok := t.inode(ino)
	if !ok || i.Unlinked > Removed {
		return nil, errf(Stale, "file %d", ino)
	}
	if i.Kind == Dir {
		return nil, errf(IsDir, "%d", ino)
	}
	if i.Kind != File {
		return nil, errf(Invalid, "%d isn't a file", ino)
	}
	return i, nil
}

// readable is file for who only reads it.
func (t *tx) readable(ino uint64) (*Inode, *Error) {
	if i, ok := t.inode(ino); ok && i.Unlinked == Kept {
		return i, nil
	}
	return t.file(ino)
}

func (t *tx) link(parent *Inode, name string, i *Inode) {
	i.Parent, i.Name, i.Unlinked = parent.Ino, name, 0
	t.put(entryKey(parent.Ino, name, i.Kind == Dir), be8(i.Ino))
	t.touch(parent)
	t.count(i.Bucket, 1, int64(i.Size))
}

// touchedLevel is the version since which masters know of Remove.Touched. Before,
// all have to leave it, or they wouldn't store the same.
const touchedLevel = 12

// touch notes that a folder's content changed: now, or when a mount has shown it
// to have. Each change gives it a later time, but for one that is saved later than
// it was done. Only a time that was set to be in the future doesn't count any more.
// That is one after Ctime, which therefore goes along with the time of a mount
// whose clock is ahead.
func (t *tx) touch(dir *Inode) {
	set := dir.Mtime > dir.Ctime
	at := t.touched
	if t.info.Level < touchedLevel {
		at, set = t.now, true
	} else if at == 0 {
		at = t.now
		if !set {
			at = max(at, dir.Mtime+1)
		}
	}
	if set || at > dir.Mtime {
		dir.Mtime, dir.Ctime = at, max(dir.Ctime, at)
	}
	t.changed(dir)
}

// unlink takes an entry out of its folder. A file whose last one that was can be
// used a while longer, by who has it open.
func (t *tx) unlink(parent *Inode, name string, i *Inode) {
	t.guard(i)
	t.free(i.Ino)
	t.del(entryKey(parent.Ino, name, i.Kind == Dir))
	t.touch(parent)
	if err := t.retained(i); err != nil {
		panic(retained{err})
	}
	if i.Links > 0 {
		t.dropLink(i, parent.Ino, name)
		t.changed(i)
		return
	}
	t.count(i.Bucket, -1, -int64(i.Size))
	if i.Kind == Dir || i.Kind == Symlink {
		t.in(i.Bucket)
		t.del(key(kInode, be8(i.Ino)))
		return
	}
	t.removed(i)
}

// removed is where every file goes in the end, however it was deleted.
func (t *tx) removed(i *Inode) {
	if err := t.retained(i); err != nil {
		panic(retained{err})
	}
	i.Unlinked, i.Parent, i.Name = Removed, 0, ""
	t.changed(i)
	t.put(key(kRemoved, be8(i.Ino)), be8(uint64(t.now)))
}

func makeEntry(t *tx, r *Make) (any, *Error) {
	t.touched = r.Touched
	p, err := t.dir(r.Parent)
	if err != nil {
		return nil, err
	}
	if !ValidName(r.Name) {
		return nil, errf(Invalid, "name %q", r.Name)
	}
	if r.Kind < File || r.Kind > BlockDev || r.Rdev != 0 && !r.Kind.Device() || len(r.Target) > 4096 || (r.Kind == Symlink) != (r.Target != "") {
		return nil, errf(Invalid, "kind %d", r.Kind)
	}
	if len(r.Verf) > 64 {
		return nil, errf(Invalid, "verifier")
	}
	if len(r.Swaps) > MaxPieces || r.Kind != File && len(r.Swaps) > 0 {
		return nil, errf(TooBig, "%d pieces", len(r.Swaps))
	}
	if r.Ino != 0 {
		if old, ok := t.inode(r.Ino); ok && old.Unlinked == 0 && old.Bucket == p.Bucket {
			t.free(old.Ino)
			return old, nil // the same request again
		} else if ok || r.Ino > t.info.NextIno {
			return nil, errf(Stale, "%d", r.Ino)
		}
	}
	if old, ok := t.lookup(p.Ino, r.Name); ok {
		if r.Verf != "" && old.Verf == r.Verf && old.Kind == r.Kind {
			t.free(old.Ino)
			return old.as(p.Ino, r.Name), nil // the same request again
		}
		if r.Replace == 0 || old.Ino != r.Replace || old.Kind != File || r.Kind != File {
			return nil, errf(Exists, "%s", r.Name)
		}
		t.unlink(p, r.Name, old)
	}
	ino := r.Ino
	if ino == 0 {
		ino = t.newIno()
	}
	t.showed(ino, r.Shown)
	i := &Inode{Ino: ino, Bucket: p.Bucket, Verf: r.Verf, Kind: r.Kind, Mode: r.Mode & 07777, UID: r.UID, GID: r.GID,
		Target: r.Target, Rdev: r.Rdev, Mtime: t.now, ChunkSize: p.ChunkSize}
	if r.Kind == Symlink {
		i.Mode, i.Size = 0777, uint64(len(r.Target))
	}
	if p.Mode&02000 != 0 { // setgid: what is made in the folder gets its group
		i.GID = p.GID
		if r.Kind == Dir {
			i.Mode |= 02000
		}
	}
	p.Implicit = false
	if r.Mtime != nil {
		i.Mtime = *r.Mtime
	}
	if r.Atime != nil {
		i.Atime = *r.Atime
	}
	t.link(p, r.Name, i)
	if len(r.Swaps) > 0 {
		size := uint64(0)
		u := t.newUses(i.Bucket, r.Receipts, r.Ticket)
		if err := t.swap(u, i, r.Swaps, &size); err != nil {
			return nil, err
		}
		if err := u.finish(); err != nil {
			return nil, err
		}
		t.resize(i, size, i.Mtime)
	}
	t.changed(i)
	return i, nil
}

func inos(t *tx, r *Inos) (any, *Error) {
	if r.Count == 0 || r.Count > 1<<20 {
		return nil, errf(Invalid, "%d numbers", r.Count)
	}
	first := t.info.NextIno + 1
	t.info.NextIno += r.Count
	t.note(first, r.Count)
	return &FirstIno{first}, nil
}

func hold(t *tx, r *Hold) (any, *Error) {
	i, err := t.dir(r.Dir)
	if err == nil {
		t.guard(i)
		t.in(i.Bucket)
		t.held = append(t.held, key(kHeld, be8(i.Ino)))
	}
	return i, err
}

// WithoutSetID is a file's mode after its owner was changed, or its content by
// somebody who isn't root. Setgid without the group being able to run it isn't
// about running it.
func WithoutSetID(mode uint32) uint32 {
	if mode&0010 != 0 {
		mode &^= 02000
	}
	return mode &^ 04000
}

func (a *Attrs) apply(i *Inode) {
	if (a.UID != nil || a.GID != nil) && i.Kind != Dir {
		i.Mode = WithoutSetID(i.Mode) // as chown does
	}
	if a.UID != nil {
		i.UID = *a.UID
	}
	if a.GID != nil {
		i.GID = *a.GID
	}
	if a.Mode != nil && i.Kind != Symlink {
		i.Mode = *a.Mode & 07777
	}
	if a.Mtime != nil {
		if i.Atime == 0 {
			i.Atime = i.Mtime // as it was shown
		}
		i.Mtime = *a.Mtime
	}
	if a.Atime != nil {
		i.Atime = *a.Atime
	}
	if a.Type != nil {
		i.Type = *a.Type
	}
	if a.Meta != nil {
		i.Meta = a.Meta
	}
}

func setAttr(t *tx, r *SetAttr) (any, *Error) {
	t.showed(r.Ino, r.Shown)
	i, ok := t.inode(r.Ino)
	if !ok || i.Unlinked > Removed {
		return nil, errf(Stale, "%d", r.Ino)
	}
	t.free(r.Ino)
	if r.IfVersion != 0 && r.IfVersion != i.Version {
		return nil, errf(Changed, "%d", r.Ino)
	}
	var by *Who
	if b, ok := t.bucketByID(i.Bucket); ok {
		var err *Error
		if by, err = b.For(r.By); err != nil {
			return nil, err
		}
	}
	if !by.May(i, MayWrite) {
		return nil, errf(Denied, "%d", r.Ino)
	}
	if err := t.retained(i); err != nil {
		return nil, err
	}
	attrs := by.narrow(r.Attrs, i)
	attrs.apply(i)
	t.changed(i)
	return i, nil
}

func remove(t *tx, r *Remove) (any, *Error) {
	t.touched = r.Touched
	p, err := t.dir(r.Parent)
	if err != nil {
		return nil, err
	}
	i, ok := t.lookup(p.Ino, r.Name)
	switch {
	case !ok:
		return nil, errf(NoEntry, "%s", r.Name)
	case !r.If.is(p):
		return nil, errf(Denied, "%s", r.Name)
	case r.Ino != 0 && i.Ino != r.Ino:
		return nil, errf(Changed, "%s", r.Name)
	case r.Version != 0 && i.Version != r.Version:
		return nil, errf(Changed, "%s", r.Name)
	case r.Dir && i.Kind != Dir:
		return nil, errf(NotDir, "%s", r.Name)
	case !r.Dir && i.Kind == Dir:
		return nil, errf(IsDir, "%s", r.Name)
	case i.Kind == Dir && !t.emptyDir(i.Ino):
		return nil, errf(NotEmpty, "%s", r.Name)
	}
	if err := t.retained(i); err != nil {
		return nil, err
	}
	t.unlink(p, r.Name, i)
	return nil, nil
}

func removeMany(t *tx, r *RemoveMany) (any, *Error) {
	if len(r.Items) > MaxRemoves {
		return nil, errf(TooBig, "%d to remove", len(r.Items))
	}
	out := make([]Code, len(r.Items))
	for n := range r.Items {
		if _, err := remove(t, &r.Items[n]); err != nil { // which looks before it changes anything
			out[n] = err.Code
		}
	}
	return out, nil
}

func rename(t *tx, r *Rename) (any, *Error) {
	t.touched = r.Touched
	from, err := t.dir(r.FromParent)
	if err != nil {
		return nil, err
	}
	to := from
	if r.ToParent != r.FromParent {
		if to, err = t.dir(r.ToParent); err != nil {
			return nil, err
		}
	}
	if !ValidName(r.ToName) {
		return nil, errf(Invalid, "name %q", r.ToName)
	}
	i, ok := t.lookup(from.Ino, r.FromName)
	if !ok {
		return nil, errf(NoEntry, "%s", r.FromName)
	}
	t.free(i.Ino)
	if from.Bucket != to.Bucket {
		return nil, errf(CrossBucket, "%s", r.FromName)
	}
	if r.Attrs != nil && i.Ino != r.Ino {
		return nil, errf(Changed, "%s", r.FromName)
	}
	if i.Kind == Dir {
		for a := to; ; {
			if a.Ino == i.Ino {
				return nil, errf(Invalid, "a folder can't be moved into itself")
			}
			if a.Parent == 0 {
				break
			}
			if a, ok = t.inode(a.Parent); !ok {
				return nil, errf(Internal, "folder %d has no parent", to.Ino)
			}
		}
	}
	if err := t.mayMove(i); err != nil {
		return nil, err
	}
	if old, ok := t.lookup(to.Ino, r.ToName); ok {
		switch {
		case old.Ino == i.Ino:
			if r.Attrs != nil {
				r.Attrs.apply(i)
				t.changed(i)
			}
			return i.as(to.Ino, r.ToName), nil // also for two names of one file: both stay
		case r.Only != 0 && old.Ino != r.Only:
			return nil, errf(Exists, "%s", r.ToName)
		case i.Kind == Dir && old.Kind != Dir:
			return nil, errf(NotDir, "%s", r.ToName)
		case i.Kind != Dir && old.Kind == Dir:
			return nil, errf(IsDir, "%s", r.ToName)
		case old.Kind == Dir && !t.emptyDir(old.Ino):
			return nil, errf(NotEmpty, "%s", r.ToName)
		}
		t.unlink(to, r.ToName, old)
	}
	t.del(entryKey(from.Ino, r.FromName, i.Kind == Dir))
	t.touch(from)
	t.moveLink(i, from.Ino, r.FromName, to.Ino, r.ToName)
	i.Ver = 0 // an id is of a path
	t.put(entryKey(to.Ino, r.ToName, i.Kind == Dir), be8(i.Ino))
	to.Implicit = false
	t.touch(to)
	if r.Attrs != nil {
		r.Attrs.apply(i)
	}
	t.changed(i)
	return i.as(to.Ino, r.ToName), nil
}

// ---- content

func build(t *tx, r *Build) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	i := &Inode{Ino: t.newIno(), Bucket: b.ID, Kind: File, Mode: b.FileMode, Mtime: t.now, Unlinked: Building, ChunkSize: b.ChunkSize}
	t.changed(i)
	t.put(key(kRemoved, be8(i.Ino)), be8(uint64(t.now)))
	return i, nil
}

func discard(t *tx, r *Discard) (any, *Error) {
	if i, ok := t.inode(r.Ino); ok && i.Unlinked == Building {
		t.removed(i)
	}
	return nil, nil
}

func patch(t *tx, r *Patch) (any, *Error) {
	t.showed(r.Ino, r.Shown)
	i, err := t.file(r.Ino)
	if err != nil {
		return nil, err
	}
	if err := t.retained(i); err != nil {
		return nil, err
	}
	if n := len(r.Swaps) + len(r.Adds); n > MaxPieces {
		return nil, errf(TooBig, "%d pieces", n)
	}
	if err := t.by(r.Ino, r.By); err != nil {
		return nil, err
	}
	was := i.Data
	size := max(i.Size, r.GrowTo)
	u := t.newUses(i.Bucket, r.Receipts, r.Ticket)
	if err := t.swap(u, i, r.Swaps, &size); err != nil {
		return nil, err
	}
	layers, err := t.layer(u, i, r.Adds, &size)
	if err != nil {
		return nil, err
	}
	if err := u.finish(); err != nil {
		return nil, err
	}
	if a := r.Attrs; a != nil {
		a.apply(i)
		if a.Mtime != nil {
			r.Mtime = *a.Mtime
		}
	}
	t.resize(i, size, r.Mtime)
	return &Patched{*i, was, layers}, nil
}

// swap replaces pieces. u.finish has to follow.
func (t *tx) swap(u *uses, i *Inode, swaps []Swap, size *uint64) *Error {
	cs := t.chunkSize(i)
	seen := map[uint64]bool{}
	for _, w := range swaps {
		if seen[w.Idx] || w.Size > cs || w.Idx > 1<<40 {
			return errf(Invalid, "piece %d", w.Idx)
		}
		seen[w.Idx] = true
		old, had := t.piece(i.Ino, w.Idx)
		if old.ID() != w.Old {
			return errf(Changed, "piece %d was changed by another", w.Idx)
		}
		p := Piece{Idx: w.Idx, Hash: w.New, Size: w.Size, Layers: w.Layers}
		if len(p.Layers) > 0 {
			p.Stamp = t.index
		}
		end := p.End()
		if end == 0 {
			if had {
				u.dropPiece(old)
				t.del(pieceKey(i.Ino, w.Idx))
			}
			continue
		}
		*size = max(*size, w.Idx*uint64(cs)+uint64(end))
		if had && old.ID() == p.ID() {
			u.again(old)
			continue
		}
		u.addPiece(p)
		if had {
			u.dropPiece(old)
		}
		t.put(pieceKey(i.Ino, w.Idx), encodePiece(p))
	}
	return nil
}

// resize records that a file's content changed.
func (t *tx) resize(i *Inode, size uint64, mtime int64) {
	switch i.Unlinked {
	case 0:
		t.count(i.Bucket, 0, int64(size)-int64(i.Size))
	case Building:
		if _, ok := t.get(key(kRemoved, be8(i.Ino))); ok {
			t.put(key(kRemoved, be8(i.Ino)), be8(uint64(t.now)))
		}
	}
	if err := t.retained(i); err != nil {
		panic(retained{err})
	}
	if mtime == 0 {
		mtime = t.now
	}
	i.Size, i.Mtime, i.ETag, i.Data = size, mtime, "", t.index
	i.Ver = 0 // an id always means the same content
	t.changed(i)
}

func truncate(t *tx, r *Truncate) (any, *Error) {
	i, err := t.file(r.Ino)
	if err != nil {
		return nil, err
	}
	t.free(r.Ino)
	if r.Size > 1<<60 {
		return nil, errf(TooBig, "%d bytes", r.Size)
	}
	res := Truncated{}
	if r.Size < i.Size {
		cs := uint64(t.chunkSize(i))
		u := t.newUses(i.Bucket, r.Receipts, r.Ticket)
		// Pieces go from the end, so whatever is left is a shorter file.
		first := (r.Size + cs - 1) / cs
		pieces, more := t.lastPieces(i.Ino, first, MaxPieces)
		size := r.Size
		if more {
			res.More = true
			size = pieces[len(pieces)-1].Idx * cs
		}
		for _, p := range pieces {
			u.dropPiece(p)
			t.del(pieceKey(i.Ino, p.Idx))
		}
		if !res.More {
			var grown uint64
			if r.Last != nil {
				if r.Last.Idx != r.Size/cs || uint64(r.Last.Size) > r.Size%cs {
					return nil, errf(Invalid, "last piece")
				}
				if err := t.swap(u, i, []Swap{*r.Last}, &grown); err != nil {
					return nil, err
				}
			} else if p, ok := t.piece(i.Ino, r.Size/cs); ok && r.Size%cs != 0 && uint64(p.End()) > r.Size%cs {
				// Its bytes beyond the new end would show if the file grew again.
				return nil, errf(Changed, "the last piece has to be cut")
			}
		}
		if err := u.finish(); err != nil {
			return nil, err
		}
		t.resize(i, size, r.Mtime)
	} else {
		if b, _ := t.bucketByID(i.Bucket); i.Unlinked == 0 {
			if err := t.room(b, int64(r.Size-i.Size)); err != nil {
				return nil, err
			}
		}
		t.resize(i, r.Size, r.Mtime)
	}
	res.Inode = *i
	return &res, nil
}

func copyPieces(t *tx, r *CopyPieces) (any, *Error) {
	from, err := t.readable(r.From)
	if err != nil {
		return nil, err
	}
	to, err := t.file(r.To)
	if err != nil {
		return nil, err
	}
	t.free(r.From)
	t.free(r.To)
	if from.Version != r.FromVersion {
		return nil, errf(Changed, "%d", r.From)
	}
	if to.Unlinked != Building || r.Count > MaxPieces {
		return nil, errf(Invalid, "copy")
	}
	if t.chunkSize(from) != t.chunkSize(to) {
		return nil, errf(NeedChunks, "%d is cut in chunks of another size", r.From)
	}
	var swaps []Swap
	for n := range r.Count {
		if p, ok := t.piece(from.Ino, r.FromIdx+n); ok {
			old, _ := t.piece(to.Ino, r.ToIdx+n)
			swaps = append(swaps, Swap{Idx: r.ToIdx + n, Old: old.ID(), New: p.Hash, Size: p.Size, Layers: p.Layers})
		}
	}
	size := to.Size
	u := t.newUses(to.Bucket, nil, 0)
	u.at = 0
	if err := t.swap(u, to, swaps, &size); err != nil {
		return nil, err
	}
	if err := u.finish(); err != nil {
		return nil, err
	}
	t.resize(to, size, 0)
	return nil, nil
}

// copyItems makes files that share the content of others.
func copyItems(t *tx, r *CopyFiles) (any, *Error) {
	if len(r.Items) > MaxCopy {
		return nil, errf(TooBig, "%d items", len(r.Items))
	}
	c := &copying{t: t, dirs: map[uint64]*Inode{}, machine: map[string]string{}}
	var out Copied
	for n := range r.Items {
		if err := c.item(&r.Items[n]); err != nil {
			if err.Code == Invalid || err.Code == Internal {
				return nil, err
			}
			out.Not = append(out.Not, NotCopied{n, err.Code})
		}
	}
	if c.uses != nil {
		if err := c.uses.finish(); err != nil {
			return nil, err
		}
	}
	return &out, nil
}

type copying struct {
	t       *tx
	uses    *uses // of the bucket copied to
	pieces  uint64
	dirs    map[uint64]*Inode // that something was put in
	machine map[string]string // of a server
}

// item makes one. It refuses before it has changed anything.
func (c *copying) item(r *CopyItem) *Error {
	t := c.t
	if r.From == 0 {
		i, ok := t.inode(r.Ino)
		if !ok || i.Unlinked != 0 {
			return errf(Stale, "%d", r.Ino)
		}
		t.free(r.Ino)
		if !r.If.is(i) {
			return errf(Denied, "%d", r.Ino)
		}
		if err := t.retained(i); err != nil {
			return err
		}
		r.Attrs.applyTo(i)
		t.changed(i)
		delete(c.dirs, r.Ino) // as it was before this
		return nil
	}
	if r.Ino == 0 || r.Ino > t.info.NextIno || !ValidName(r.Name) {
		return errf(Invalid, "copy to %q as %d", r.Name, r.Ino)
	}
	if _, ok := t.inode(r.Ino); ok {
		return nil // the same request again
	}
	p := c.dirs[r.Parent]
	if p == nil {
		var err *Error
		if p, err = t.dir(r.Parent); err != nil {
			return errf(NoEntry, "folder %d", r.Parent)
		}
	}
	if c.uses == nil {
		c.uses = t.newUses(p.Bucket, nil, 0)
		c.uses.at = 0
	} else if c.uses.bucket != p.Bucket {
		return errf(Invalid, "copy to several buckets")
	}
	if !r.If.is(p) {
		return errf(Denied, "folder %d", r.Parent)
	}
	from, ok := t.inode(r.From)
	if !ok || from.Unlinked == Building || from.Unlinked > Removed && from.Unlinked != Kept {
		return errf(Stale, "%d", r.From)
	}
	t.free(r.From)
	if r.Version != 0 && from.Version != r.Version {
		return errf(Changed, "%d", r.From)
	}
	old, exists := t.lookup(p.Ino, r.Name)
	if exists && (old.Ino != r.Replace || old.Kind == Dir) {
		return errf(Exists, "%s", r.Name)
	}
	if exists {
		if err := t.retained(old); err != nil {
			return err
		}
	}
	var pieces []Piece
	if from.Kind == File {
		grow := int64(from.Size)
		if exists && old.Links == 0 {
			grow -= int64(old.Size)
		}
		b, _ := t.bucketByID(p.Bucket)
		if err := t.room(b, grow); err != nil {
			return err
		}
		var err *Error
		if pieces, err = c.content(from, p); err != nil {
			return err
		}
	}
	c.dirs[p.Ino] = p
	if exists {
		t.unlink(p, r.Name, old)
	}
	i := &Inode{Ino: r.Ino, Bucket: p.Bucket, Kind: from.Kind, Mode: from.Mode, UID: from.UID, GID: from.GID, Size: from.Size,
		Mtime: from.Mtime, Atime: from.Atime, Data: t.index, Target: from.Target, Rdev: from.Rdev, ETag: from.ETag, Type: from.Type, Meta: from.Meta, Tags: from.Tags, ChunkSize: p.ChunkSize}
	r.Attrs.applyTo(i)
	for _, x := range pieces {
		c.uses.addPiece(x)
		t.put(pieceKey(i.Ino, x.Idx), encodePiece(x))
	}
	p.Implicit = false
	t.link(p, r.Name, i)
	t.changed(i)
	return nil
}

// content returns a file's pieces, if there aren't too many and all are stored
// on enough machines for the bucket that is copied to.
func (c *copying) content(from, to *Inode) ([]Piece, *Error) {
	cs := uint64(c.t.chunkSize(from))
	if from.Size > 0 && cs != uint64(c.t.chunkSize(to)) {
		return nil, errf(NeedChunks, "%d is cut in chunks of another size", from.Ino)
	}
	n := (from.Size + cs - 1) / cs
	if c.pieces+n > MaxPieces {
		return nil, errf(TooBig, "%d pieces", c.pieces+n)
	}
	var l []Piece
	for idx := range n {
		p, ok := c.t.piece(from.Ino, idx)
		if !ok {
			continue // all zeros
		}
		if p.Size > 0 && !c.stored(p.Hash) {
			return nil, errf(NeedChunks, "%s", p.Hash)
		}
		for _, x := range p.Layers {
			if !c.stored(x.Hash) {
				return nil, errf(NeedChunks, "%s", x.Hash)
			}
		}
		l = append(l, p)
	}
	c.pieces += n
	return l, nil
}

// stored says whether a chunk is on enough machines for the bucket copied to.
func (c *copying) stored(h Hash) bool {
	x, ok := c.uses.chunks[h]
	if !ok {
		if x, ok = c.t.chunk(h); !ok {
			return false
		}
	}
	return c.machines(x.Copies) >= c.uses.writes || c.uses.enough(x.Copies, c.uses.writes)
}

func (c *copying) machines(copies []Copy) int {
	var seen []string
	for _, x := range copies {
		m, ok := c.machine[x.Server]
		if !ok {
			m = c.t.machine(x.Server)
			c.machine[x.Server] = m
		}
		if m != "" && !slices.Contains(seen, m) {
			seen = append(seen, m)
		}
	}
	return len(seen)
}

// is says whether that is what i has. Without any, it is.
func (p *Perm) is(i *Inode) bool { return p == nil || *p == PermOf(i) }

func PermOf(i *Inode) Perm { return Perm{i.Mode, i.UID, i.GID} }

// applyTo is apply for a file that is like another: setuid and setgid stay.
func (a *Attrs) applyTo(i *Inode) {
	if a == nil {
		return
	}
	mode := i.Mode
	if a.Mode != nil {
		mode = *a.Mode
	}
	x := *a
	x.Mode = &mode
	x.apply(i)
}

// ---- objects

func putObject(t *tx, r *PutObject) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	names, isDir, err := SplitPath(r.Path)
	if err != nil {
		return nil, err
	}
	if isDir && (r.Size != 0 || r.Ino != 0) {
		return nil, errf(Invalid, "a folder has no content")
	}
	if len(r.ETag) > maxID {
		return nil, errf(Invalid, "an ETag of %d bytes", len(r.ETag))
	}
	p, _ := t.inode(b.Root)
	if p == nil {
		return nil, errf(Internal, "bucket %s has no root", b.Name)
	}
	if r.Parent != 0 {
		if p, err = t.dir(r.Parent); err != nil {
			return nil, err
		}
		if p.Bucket != b.ID || len(names) != 1 || isDir {
			return nil, errf(Invalid, "%q in folder %d", r.Path, r.Parent)
		}
		if !r.If.is(p) {
			return nil, errf(Denied, "%s", r.Path)
		}
	}
	by, err := b.For(r.By)
	if err == nil {
		err = t.mayPut(by, p, names, isDir)
	}
	if err != nil {
		return nil, err
	}
	own := func() (uint32, uint32) {
		if by != nil {
			return by.Owner(p)
		}
		if r.Inherit {
			return p.UID, p.GID
		}
		return r.UID, r.GID
	}
	there := false // the folder named
	for k, n := range names {
		if k == len(names)-1 && !isDir {
			break
		}
		next, ok := t.lookup(p.Ino, n)
		there = ok
		if !ok {
			uid, gid := own()
			next = &Inode{Ino: t.newIno(), Bucket: b.ID, Kind: Dir, Mode: b.DirMode, UID: uid, GID: gid, Mtime: t.now, Implicit: true, ChunkSize: b.ChunkSize}
			if by != nil {
				next.Mode |= p.Mode & 02000
			}
			t.link(p, n, next)
			t.changed(next)
		} else if next.Kind != Dir {
			return nil, errf(NotDir, "%s", n)
		}
		p = next
	}
	if r.Upload != "" {
		if _, ok := t.get(key(kUpload, []byte(r.Upload))); !ok {
			return nil, errf(NoEntry, "no upload %s", r.Upload)
		}
	}
	if isDir {
		there = there && !p.Implicit
		switch {
		case r.IfAbsent && there:
			return nil, errf(Changed, "%s exists", r.Path)
		case r.IfMatch != "" && !there:
			return nil, errf(NoEntry, "%s", r.Path)
		case r.IfMatch != "" && p.Tag() != r.IfMatch:
			return nil, errf(Changed, "%s", r.Path)
		}
		p.Implicit = false
		attrs := by.narrow(r.Attrs, p)
		attrs.apply(p)
		p.Tags = r.Tags
		t.changed(p)
		return p, nil
	}
	name, path := names[len(names)-1], r.Path
	asS3 := b.Versioning != Unversioned && (r.Parent == 0 || r.Keep)
	if asS3 && r.Parent != 0 {
		path = t.pathOf(p, name)
	}
	old, exists := t.lookup(p.Ino, name)
	switch {
	case exists && old.Kind == Dir:
		return nil, errf(IsDir, "%s", r.Path)
	case r.Parent != 0 && (exists != (r.Replace != 0) || exists && old.Ino != r.Replace):
		return nil, errf(Exists, "%s", r.Path)
	case r.IfAbsent && exists:
		return nil, errf(Changed, "%s exists", r.Path)
	case r.IfMatch != "" && !exists:
		return nil, errf(NoEntry, "%s", r.Path)
	case r.IfMatch != "" && old.Tag() != r.IfMatch:
		return nil, errf(Changed, "%s", r.Path)
	}

	var i *Inode
	if r.Ino != 0 {
		if i, err = t.file(r.Ino); err != nil {
			return nil, err
		}
		if i.Unlinked != Building || i.Bucket != b.ID {
			return nil, errf(Invalid, "%d isn't a file being built for this bucket", r.Ino)
		}
		t.del(key(kRemoved, be8(i.Ino)))
	} else {
		if len(r.Pieces) > MaxPieces {
			return nil, errf(TooBig, "%d pieces", len(r.Pieces))
		}
		i = &Inode{Ino: t.newIno(), Bucket: b.ID, Kind: File, Data: t.index, ChunkSize: b.ChunkSize}
		var swaps []Swap
		for _, c := range r.Pieces {
			swaps = append(swaps, Swap{Idx: c.Idx, New: c.Hash, Size: c.Size})
		}
		u := t.newUses(b.ID, r.Receipts, r.Ticket)
		if err := t.swap(u, i, swaps, &i.Size); err != nil {
			return nil, err
		}
		if err := u.finish(); err != nil {
			return nil, err
		}
	}
	if i.Size > r.Size {
		return nil, errf(Invalid, "pieces reach %d, beyond the size of %d", i.Size, r.Size)
	}
	grow := int64(r.Size)
	if exists && old.Links == 0 && !(asS3 && b.keepable(old)) {
		grow -= int64(old.Size)
	}
	if err := t.room(b, grow); err != nil {
		return nil, err
	}
	i.Size, i.Mode, i.Mtime = r.Size, b.FileMode, t.now
	i.UID, i.GID = own()
	if exists {
		if old.Kind == File { // replaced over S3, a file keeps its owner and mode
			i.Mode, i.UID, i.GID = old.Mode, old.UID, old.GID
		}
		if asS3 {
			t.replace(b, path, p, name, old)
		} else {
			t.unlink(p, name, old)
		}
	}
	if asS3 {
		if b.Versioning == Suspended {
			t.dropNull(b, path)
		} else {
			i.Ver = t.newVersion()
		}
	}
	i.Tags = r.Tags
	if r.Lock != nil || b.Lock != nil && asS3 {
		if i.Lock, err = t.lockFor(b, r.Lock); err != nil {
			return nil, err
		}
	}
	attrs := by.narrow(r.Attrs, i)
	attrs.apply(i)
	i.ETag = r.ETag
	t.link(p, name, i)
	t.changed(i)
	if r.Upload != "" {
		t.endUpload(r.Upload)
	}
	return i, nil
}

func removeObject(t *tx, r *RemoveObject) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	names, isDir, err := SplitPath(r.Path)
	if err != nil {
		return nil, err
	}
	if r.Version != "" {
		return removeVersion(t, b, r)
	}
	by, err := b.For(r.By)
	if err != nil {
		return nil, err
	}
	if b.Versioning != Unversioned && !isDir {
		return removeKeeping(t, b, r, by, names)
	}
	i, _ := t.inode(b.Root)
	above := []*Inode{}
	for _, n := range names {
		above = append(above, i)
		if i.Kind != Dir {
			return nil, nil
		}
		if !by.May(i, MayExec) {
			return nil, errf(Denied, "%s", r.Path)
		}
		if i, ok = t.lookup(i.Ino, n); !ok {
			if r.IfMatch != "" {
				return nil, errf(NoEntry, "%s", r.Path)
			}
			return nil, nil
		}
	}
	if isDir != (i.Kind == Dir) {
		return nil, nil
	}
	if !by.mayTake(above[len(above)-1], i) {
		return nil, errf(Denied, "%s", r.Path)
	}
	if r.IfMatch != "" && i.Tag() != r.IfMatch {
		return nil, errf(Changed, "%s", r.Path)
	}
	if isDir && !t.emptyDir(i.Ino) {
		i.Implicit = true // the folder stays while something is in it
		t.changed(i)
		return nil, nil
	}
	t.unlink(above[len(above)-1], names[len(names)-1], i)
	for k := len(above) - 1; k > 0 && above[k].Implicit && t.emptyDir(above[k].Ino) && by.mayTake(above[k-1], above[k]); k-- {
		t.unlink(above[k-1], above[k].Name, above[k])
	}
	return nil, nil
}

// ---- multipart uploads

func startUpload(t *tx, r *StartUpload) (any, *Error) {
	b, ok := t.bucket(r.Bucket)
	if !ok {
		return nil, errf(NoBucket, "%s", r.Bucket)
	}
	names, isDir, err := SplitPath(r.Path)
	if err != nil || isDir {
		return nil, errf(Invalid, "path %q", r.Path)
	}
	if root, ok := t.inode(b.Root); ok {
		by, err := b.For(r.By)
		if err == nil {
			err = t.mayPut(by, root, names, false)
		}
		if err != nil {
			return nil, err
		}
	}
	if r.ID == "" || len(r.ID) > maxID || strings.ContainsRune(r.ID, 0) {
		return nil, errf(Invalid, "upload id")
	}
	if _, ok := t.get(key(kUpload, []byte(r.ID))); ok {
		return nil, errf(Exists, "upload %s", r.ID)
	}
	if r.Lock != nil { // sooner than after all parts
		if _, err := t.lockFor(b, r.Lock); err != nil {
			return nil, err
		}
	}
	t.save(key(kUpload, []byte(r.ID)), &Upload{ID: r.ID, Bucket: b.ID, Path: r.Path, Type: r.Type, Meta: r.Meta, At: t.now, User: r.User, Key: r.Key, Tags: r.Tags, Lock: r.Lock})
	return nil, nil
}

func putPart(t *tx, r *PutPart) (any, *Error) {
	u, ok := load[Upload](t, key(kUpload, []byte(r.Upload)))
	if !ok {
		return nil, errf(NoEntry, "upload %s", r.Upload)
	}
	i, err := t.file(r.Part.Ino)
	if err != nil {
		return nil, err
	}
	if i.Unlinked != Building || i.Bucket != u.Bucket || r.Part.N < 1 || r.Part.N > 10000 || i.Size != r.Part.Size || len(r.Part.ETag) > maxID {
		return nil, errf(Invalid, "part %d", r.Part.N)
	}
	k := partKey(r.Upload, r.Part.N)
	if old, ok := load[Part](t, k); ok && old.Ino != i.Ino {
		if o, ok := t.inode(old.Ino); ok {
			t.removed(o)
		}
	}
	t.del(key(kRemoved, be8(i.Ino))) // it lasts as long as the upload
	r.Part.At = t.now
	t.save(k, &r.Part)
	return nil, nil
}

func endUpload(t *tx, r *EndUpload) (any, *Error) {
	if _, ok := t.get(key(kUpload, []byte(r.ID))); !ok {
		return nil, errf(NoEntry, "upload %s", r.ID)
	}
	t.endUpload(r.ID)
	return nil, nil
}

func (t *tx) endUpload(id string) {
	var inos []uint64
	var keys [][]byte
	t.scan(partKey(id, 0)[:len(id)+2], nil, true, func(k, v []byte) bool {
		var p Part
		if err := unmarshal(v, &p); err != nil {
			panic(storeError{err})
		}
		inos, keys = append(inos, p.Ino), append(keys, k)
		return true
	})
	for n, ino := range inos {
		if i, ok := t.inode(ino); ok {
			t.removed(i)
		}
		t.del(keys[n])
	}
	t.del(key(kUpload, []byte(id)))
}

// purge drops a removed file's pieces, some at a time.
func purge(t *tx, r *Purge) (any, *Error) {
	left, err := purgeOne(t, r.Ino, MaxPieces)
	if err != nil {
		return nil, err
	}
	for _, ino := range r.Also {
		if left <= 0 {
			break
		}
		n, err := purgeOne(t, ino, left)
		if err != nil && err.Code != Invalid { // that is said before anything is changed
			return nil, err
		}
		left = n
	}
	return nil, nil
}

// purgeOne drops at most so many pieces, and says how many of those are left.
func purgeOne(t *tx, ino uint64, most int) (int, *Error) {
	at, ok := t.get(key(kRemoved, be8(ino)))
	if !ok {
		return most, nil
	}
	i, ok := t.inode(ino)
	if !ok {
		t.del(key(kRemoved, be8(ino)))
		return most, nil
	}
	keep := t.time.Removed
	if i.Unlinked == Building {
		keep = t.time.Build
	}
	if i.Unlinked == 0 || t.now-int64(be8u(at)) < keep {
		return most, errf(Invalid, "%d isn't to be purged", ino)
	}
	if i.Unlinked != Removed+1 {
		i.Unlinked = Removed + 1 // from here on it can't be read: a missing piece would look like zeros
		t.changed(i)
		t.put(key(kRemoved, be8(ino)), be8(0))
	}
	u := t.newUses(i.Bucket, nil, 0)
	pieces, more := t.lastPieces(i.Ino, 0, most)
	for _, p := range pieces {
		u.dropPiece(p)
		t.del(pieceKey(i.Ino, p.Idx))
	}
	if !more {
		t.in(i.Bucket)
		t.del(key(kInode, be8(i.Ino)))
		t.del(key(kRemoved, be8(i.Ino)))
		for _, l := range t.locks(i.Ino) {
			t.del(key(kSessLock, be8(l.Session), be8(i.Ino)))
		}
		t.del(key(kLock, be8(i.Ino)))
	}
	return most - len(pieces), u.finish()
}
