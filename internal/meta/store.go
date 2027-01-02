package meta

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

// The keys. Each kind of record has a letter; numbers are big endian so they
// sort. Folder entries sort as S3 lists them, a folder's name ending in "/".
func be8(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func key(letter byte, parts ...[]byte) []byte {
	k := []byte{letter}
	for _, p := range parts {
		k = append(k, p...)
	}
	return k
}

const (
	kInfo      = 'm' // m -> Info, m+"applied", m+"timing"
	kBucket    = 'b' // name -> Bucket
	kBucketID  = 'B' // id8 -> name
	kInode     = 'i' // ino8 -> Inode
	kEntry     = 'd' // parent8 name ["/"] -> ino8
	kPiece     = 'f' // ino8 idx8 -> size4 hash
	kChunk     = 'c' // hash -> Chunk
	kCondemned = 'x' // server 0 stamp -> Condemned
	kLeaving   = 'X' // server 0 disk -> bytes8: how much of that disk is condemned
	kServer    = 's' // id -> Server
	kUser      = 'u' // access key -> User
	kSession   = 'S' // id8 -> Session
	kGateway   = 'g' // name -> session id8
	kAnswer    = 'q' // session8 seq8 -> Reply
	kLock      = 'l' // ino8 -> []Lock
	kSessLock  = 'L' // session8 ino8 -> nothing: files a session has locks on
	kRemoved   = 't' // ino8 -> time8: files removed or being built
	kUpload    = 'p' // id -> Upload
	kPart      = 'P' // upload id 0 n8 -> Part
	kCount     = 'n' // bucket id8 -> files8 bytes8
	kLink      = 'N' // ino8 parent8 name -> nothing: a file's names but the one its inode has
	kLike      = 'y' // ino8 -> like: folders that are still to be filled
	kLiked     = 'Y' // from8 ino8 -> nothing: the same by what they are like
	kJournal   = 'j' // ino8 -> Journal
	kHeld      = 'h' // ino8: never stored, only told to gateways
	kSnapshot  = 'z' // bucket id8 name -> Snapshot
	kSnapDir   = 'Z' // ino8 of a bucket's root -> ino8 name: the folder with its snapshots
	kDrop      = 'D' // ino8 -> nothing: folders of deleted snapshots
	kTree      = 'T' // ino8 -> nothing: removed folders with what is in them: see removetree.go
)

// tx is one entry's changes. They are kept aside until it has succeeded, so an
// entry that is refused changes nothing.
type tx struct {
	b       pebble.Reader     // the entries before this one included
	dirty   map[string][]byte // nil value: deleted
	order   []string
	index   uint64
	now     int64
	info    Info
	time    Timing
	sess    uint64
	touched int64 // when the folder changed, if not now
	shown   int64 // when the inode of shownOf did, if not now
	shownOf uint64
	again   bool               // it was answered before
	held    [][]byte           // keys to tell of although nothing changed
	ended   uint64             // the session that did, and kept locks
	buckets map[uint32]*Bucket // for reading only
	wants   map[wantKey]Demand // read before
	on      map[string]string  // the machines of servers, read before
	short   []Hash             // chunks used now that are to have more copies
	where   uint32             // the bucket that all it changed is in
	wide    bool               // it is more than one
	rights  bool               // what a key may do has changed
	filling bool               // what it makes was never seen by anybody
	snaps   bool               // it may change snapshots
	filled  map[uint64]bool    // folders, by this entry
	recent  *recent            // of the state, nil to have all read from b
	addrs   *addresses         // of the state, nil to read them from b
	before  map[string][]byte  // with recent: what entries before this one in b changed
	asker   *asker             // set for queries: see shows
	taking  bool               // this is of a journal that is taken in
	saw     func(uint64)       // if set, is told of each folder that is looked at, or into
}

// get reads what this entry has written, or what was there.
func (t *tx) get(k []byte) ([]byte, bool) {
	if t.dirty != nil {
		if v, ok := t.dirty[string(k)]; ok {
			return v, v != nil
		}
	}
	if v, ok := t.getRecent(k); ok {
		return v, v != nil
	}
	v, c, err := t.b.Get(k)
	if errors.Is(err, pebble.ErrNotFound) {
		t.remember(k, nil)
		return nil, false
	}
	if err != nil {
		panic(storeError{err})
	}
	v = append([]byte{}, v...)
	c.Close()
	t.remember(k, v)
	return v, true
}

// getNew is get for a key that most likely isn't there. That is known from the
// filters in memory alone, for which Pebble has to be asked in this way: Get
// reads the last level, where most is, without them.
func (t *tx) getNew(k []byte) ([]byte, bool) {
	if v, ok := t.dirty[string(k)]; ok {
		return v, v != nil
	}
	it, err := t.b.NewIter(&pebble.IterOptions{UseL6Filters: true})
	if err != nil {
		panic(storeError{err})
	}
	var v []byte
	ok := it.SeekPrefixGE(k)
	if ok {
		v = append([]byte{}, it.Value()...)
	}
	if err := it.Close(); err != nil { // that of the seek too
		panic(storeError{err})
	}
	return v, ok
}

func (t *tx) put(k, v []byte) {
	t.changes(k)
	if v == nil {
		v = []byte{}
	}
	t.dirty[string(k)] = v
}

func (t *tx) del(k []byte) {
	t.changes(k)
	t.dirty[string(k)] = nil
}

// changes is for each key before it is changed.
func (t *tx) changes(k []byte) {
	if _, ok := t.dirty[string(k)]; !ok {
		t.order = append(t.order, string(k))
	}
	if k[0] == kServer {
		t.on = nil
	}
}

func (t *tx) flush(w pebble.Writer) error {
	for _, k := range t.order {
		v := t.dirty[k]
		t.changedBefore(k, v)
		var err error
		if v == nil {
			err = w.Delete([]byte(k), nil)
		} else {
			err = w.Set([]byte(k), v, nil)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// storeError is a failure of the disk, which ends this master's part. It is
// passed up by panic so that it can't be taken for a refusal, which has to be
// the same on every master.
type storeError struct{ err error }

func load[T any](t *tx, k []byte) (*T, bool) {
	b, ok := t.get(k)
	if !ok {
		return nil, false
	}
	return unpack[T](b), true
}

func unpack[T any](b []byte) *T {
	v := new(T)
	if err := unmarshal(b, v); err != nil {
		panic(storeError{err})
	}
	return v
}

func (t *tx) save(k []byte, v any) {
	b, err := marshal(v)
	if err != nil {
		panic(storeError{err})
	}
	t.put(k, b)
}

// scan walks the keys with a prefix from after start on, as they were before
// this entry, until fn returns false. Values are only valid during fn.
func (t *tx) scan(prefix, start []byte, values bool, fn func(k, v []byte) bool) {
	if t.recent != nil && start == nil && string(prefix) == string(kServer) && !t.serversChanged() {
		t.scanServers(fn)
		return
	}
	t.scanStored(prefix, start, values, fn)
}

func (t *tx) scanStored(prefix, start []byte, values bool, fn func(k, v []byte) bool) {
	it := t.iter(prefix)
	defer closeIter(it)
	if start == nil {
		start = prefix
	}
	for ok := it.SeekGE(start); ok; ok = it.Next() {
		var v []byte
		if values {
			x, err := it.ValueAndErr()
			if err != nil {
				panic(storeError{err})
			}
			v = append([]byte{}, x...)
		}
		if !fn(append([]byte{}, it.Key()...), v) {
			return
		}
	}
}

// iter goes through the keys with a prefix. It has to be ended by closeIter.
func (t *tx) iter(prefix []byte) *pebble.Iterator {
	it, err := t.b.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: after(prefix)})
	if err != nil {
		panic(storeError{err})
	}
	return it
}

// closeIter ends an iterator, and panics if that ended early for an error.
func closeIter(it *pebble.Iterator) {
	if err := it.Close(); err != nil {
		panic(storeError{err})
	}
}

// after is the first key beyond all with a prefix.
func after(prefix []byte) []byte {
	k := append([]byte{}, prefix...)
	for i := len(k) - 1; i >= 0; i-- {
		if k[i]++; k[i] != 0 {
			return k[:i+1]
		}
	}
	return nil
}

func (t *tx) inode(ino uint64) (*Inode, bool) {
	i, ok := load[Inode](t, key(kInode, be8(ino)))
	if ok {
		t.sees(i)
	}
	return i, ok
}

func (t *tx) sees(i *Inode) {
	if t.saw == nil {
		return
	}
	if i.Kind == Dir {
		t.saw(i.Ino)
	} else if i.Parent != 0 {
		t.saw(i.Parent)
	}
}

// inodes is for many inodes, as of a folder. Those made one after another are next
// to each other, and to go to the next takes much less than to look for it.
type inodes struct {
	t  *tx
	it *pebble.Iterator // nil before the first
}

func (x *inodes) get(ino uint64) (*Inode, bool) {
	if x.t.dirty != nil || x.t.recent != nil { // which has others than are stored
		return x.t.inode(ino)
	}
	k, ok := key(kInode, be8(ino)), false
	if x.it == nil {
		x.it = x.t.iter(key(kInode))
	} else if x.it.Valid() && be8u(x.it.Key()[1:])+1 == ino {
		ok = x.it.Next() && bytes.Equal(x.it.Key(), k)
	}
	if !ok {
		ok = x.it.SeekGE(k) && bytes.Equal(x.it.Key(), k)
	}
	if !ok {
		return nil, false // an error is told of by close
	}
	v, err := x.it.ValueAndErr()
	if err != nil {
		panic(storeError{err})
	}
	i := unpack[Inode](bytes.Clone(v))
	x.t.sees(i)
	return i, true
}

func (x *inodes) close() {
	if x.it != nil {
		closeIter(x.it)
	}
}
func (t *tx) saveInode(i *Inode) {
	t.guard(i)
	t.save(key(kInode, be8(i.Ino)), i)
}

// shownLevel is the version since which masters know of Make.Shown and the others.
const shownLevel = 13

// showed notes when an inode changed for a mount that has shown it to have.
func (t *tx) showed(ino uint64, at int64) { t.shownOf, t.shown = ino, at }

// changed notes that the inode is changed by this entry.
func (t *tx) changed(i *Inode) {
	i.Version = t.index
	at := t.now
	if t.shown != 0 && t.shownOf == i.Ino {
		at = t.shown
	}
	switch {
	case t.info.Level < touchedLevel:
		i.Ctime = t.now
	case t.info.Level < shownLevel:
		i.Ctime = max(i.Ctime, t.now) // see touch
	case i.Kind != Dir && at < i.Ctime: // by a clock that is behind another
		i.Ctime++
	default:
		i.Ctime = max(i.Ctime, at)
	}
	t.in(i.Bucket)
	t.saveInode(i)
}

// in notes the bucket that something is changed in, of what gateways are told of.
func (t *tx) in(bucket uint32) {
	t.wide = t.wide || t.where != 0 && t.where != bucket
	t.where = bucket
}

func (t *tx) bucket(name string) (*Bucket, bool) { return load[Bucket](t, key(kBucket, []byte(name))) }

func (t *tx) bucketByID(id uint32) (*Bucket, bool) {
	n, ok := t.get(key(kBucketID, be8(uint64(id))))
	if !ok {
		return nil, false
	}
	return t.bucket(string(n))
}

// asking is bucketByID for what a bucket asks of its chunks. While reading, each
// is read once.
func (t *tx) asking(id uint32) (*Bucket, bool) {
	if b := t.buckets[id]; b != nil {
		return b, true
	}
	b, ok := t.bucketByID(id)
	if ok && t.dirty == nil {
		if t.buckets == nil {
			t.buckets = map[uint32]*Bucket{}
		}
		t.buckets[id] = b
	}
	return b, ok
}

func entryKey(parent uint64, name string, dir bool) []byte {
	k := key(kEntry, be8(parent), []byte(name))
	if dir {
		k = append(k, '/')
	}
	return k
}

// lookup finds a name in a folder.
func (t *tx) lookup(parent uint64, name string) (*Inode, bool) {
	if t.saw != nil {
		t.saw(parent)
	}
	t.open(parent)
	for _, dir := range []bool{false, true} {
		if v, ok := t.get(entryKey(parent, name, dir)); ok {
			i, found := t.inode(binary.BigEndian.Uint64(v))
			if !found {
				panic(storeError{errf(Internal, "entry %q of folder %d names a missing file", name, parent)})
			}
			return i, true
		}
	}
	return t.snapshots(parent, name)
}

func (t *tx) emptyDir(ino uint64) bool {
	if t.saw != nil {
		t.saw(ino)
	}
	t.open(ino)
	empty := true
	prefix := key(kEntry, be8(ino))
	t.scan(prefix, nil, false, func(k, _ []byte) bool {
		if v, ok := t.dirty[string(k)]; ok && v == nil {
			return true // removed by this entry
		}
		empty = false
		return false
	})
	for k, v := range t.dirty { // any order: only whether there is one matters
		if v != nil && bytes.HasPrefix([]byte(k), prefix) {
			empty = false
		}
	}
	return empty
}

func (t *tx) count(bucket uint32, files, bytes int64) {
	k := key(kCount, be8(uint64(bucket)))
	v, _ := t.get(k)
	if len(v) != 16 {
		v = make([]byte, 16)
	}
	t.put(k, append(be8(uint64(int64(binary.BigEndian.Uint64(v))+files)), be8(uint64(int64(binary.BigEndian.Uint64(v[8:]))+bytes))...))
}

// room says whether files of a bucket may grow by so many bytes. What a mount has
// told a program is written isn't asked about: that is up to the mount, before it
// says so.
func (t *tx) room(b *Bucket, grow int64) *Error {
	if b == nil || b.Quota == 0 || grow <= 0 {
		return nil
	}
	has := int64(0)
	if v, _ := t.get(key(kCount, be8(uint64(b.ID)))); len(v) == 16 {
		has = int64(be8u(v[8:]))
	}
	if b.Versioning != Unversioned {
		_, old := t.oldCount(b.ID)
		has += old
	}
	if has+grow <= int64(b.Quota) {
		return nil
	}
	return errf(Quota, "the files of bucket %s may have %d bytes, and have %d", b.Name, b.Quota, has)
}

func pieceKey(ino, idx uint64) []byte { return key(kPiece, be8(ino), be8(idx)) }

func (t *tx) piece(ino, idx uint64) (Piece, bool) {
	v, ok := t.get(pieceKey(ino, idx))
	if !ok {
		return Piece{Idx: idx}, false
	}
	return decodePiece(idx, v), true
}

func leavingKey(server, disk string) []byte {
	return key(kLeaving, []byte(server), []byte{0}, []byte(disk))
}

func condemnedKey(server string, s Stamp) []byte {
	return key(kCondemned, []byte(server), []byte{0}, s[:])
}
func partKey(upload string, n int) []byte {
	return key(kPart, []byte(upload), []byte{0}, be8(uint64(n)))
}
