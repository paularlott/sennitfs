// Package meta is what the masters agree on: buckets, folders, files, where
// each chunk is, users, sessions and locks. It changes only by applying the
// log's entries in order, so everything here has to come out the same on every
// master: no clocks, no randomness, no maps walked in Go's order.
package meta

import (
	"fmt"
	"slices"

	"github.com/paularlott/sennitfs/internal/chunkstore"
)

type (
	Hash  = chunkstore.Hash
	Stamp = chunkstore.Stamp
)

// Code says what went wrong, in a way that survives the network.
type Code string

const (
	OK          Code = ""
	NoEntry     Code = "no-entry"
	Exists      Code = "exists"
	NotDir      Code = "not-dir"
	IsDir       Code = "is-dir"
	NotEmpty    Code = "not-empty"
	Invalid     Code = "invalid"
	CrossBucket Code = "cross-bucket"
	Stale       Code = "stale"        // the file is gone
	Changed     Code = "changed"      // a condition on its version, tag or content isn't met
	NeedChunks  Code = "need-chunks"  // Error.Chunks have to be uploaded (again)
	NoSession   Code = "no-session"   // ended; whether earlier requests were made is unknown
	Locked      Code = "locked"       // Error.Lock is in the way
	NoBucket    Code = "no-bucket"    //
	Denied      Code = "denied"       //
	ReadOnly    Code = "read-only"    // a snapshot
	NotActive   Code = "not-active"   // ask another master
	Unavailable Code = "unavailable"  // not enough masters or chunk servers now
	Lost        Code = "lost"         // content that has no copy on any disk. Clients find that, not masters
	TooBig      Code = "too-big"      //
	Quota       Code = "quota"        // the bucket may not get any larger
	Full        Code = "full"         // no room on the disks: nothing was done, and asking again soon is in vain
	TooMany     Code = "too-many"     // names of one file
	Internal    Code = "internal"     //
	NoWatcher   Code = "no-watcher"   // begin anew, knowing nothing
	Unfilled    Code = "unfilled"     // Error.Ino is in the way, see like.go. Clients never get this
	Retained    Code = "retained"     // a file that nobody may change or delete yet: see objectlock.go
	Journaled   Code = "journaled"    // the same for a file: see journals.go
	JournalGone Code = "journal-gone" // it was taken in by the active master
)

// Error is the failure of a request. It is part of the state's answer, so the
// same on every master.
type Error struct {
	Code   Code   `msgpack:"c"`
	Text   string `msgpack:"t,omitempty"`
	Chunks []Hash `msgpack:"h,omitempty"`
	Lock   *Lock  `msgpack:"l,omitempty"`
	Ino    uint64 `msgpack:"i,omitempty"`
	Marker string `msgpack:"m,omitempty"` // the id of the delete marker that is there instead
}

func (e *Error) Error() string {
	if e.Text == "" {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Text
}

// Is makes errors.Is(err, &Error{Code: X}) match by code.
func (e *Error) Is(o error) bool {
	x, ok := o.(*Error)
	return ok && x.Code == e.Code
}

func errf(c Code, f string, a ...any) *Error { return &Error{Code: c, Text: fmt.Sprintf(f, a...)} }

// Err is a value to compare with: errors.Is(err, meta.Err(meta.NoEntry)).
func Err(c Code) error { return &Error{Code: c} }

type Kind uint8

const (
	File Kind = iota + 1
	Dir
	Symlink
	// Those that only the kernel of a machine that mounts them gives a meaning.
	Fifo
	Socket
	CharDev
	BlockDev
)

// Device says whether it has a device's number.
func (k Kind) Device() bool { return k == CharDev || k == BlockDev }

// MaxLinks is the most names a file can have. Each is a record of its own, so
// this is only to be under what clients count with.
const MaxLinks = 1_000_000

// Inode is a file, folder, symbolic link or special file. Times are Unix nanoseconds.
type Inode struct {
	Ino     uint64 `msgpack:"i"`
	Bucket  uint32 `msgpack:"b"`
	Kind    Kind   `msgpack:"k"`
	Mode    uint32 `msgpack:"m"` // permission bits, with setuid, setgid and sticky as on disk (07777)
	UID     uint32 `msgpack:"u"`
	GID     uint32 `msgpack:"g"`
	Size    uint64 `msgpack:"s"`
	Mtime   int64  `msgpack:"mt"`
	Ctime   int64  `msgpack:"ct"`
	Version uint64 `msgpack:"v"`            // index of the log entry that last changed it
	Data    uint64 `msgpack:"da"`           // the same for its content alone
	Verf    string `msgpack:"vf,omitempty"` // of the request that made it
	Parent  uint64 `msgpack:"p"`            // 0 for a bucket's root and what is in no folder
	Name    string `msgpack:"n"`
	Target  string `msgpack:"t,omitempty"` // of a symbolic link
	ETag    string `msgpack:"e,omitempty"` // as S3 stored it, "" once changed another way
	Type    string `msgpack:"y,omitempty"` // content type
	Meta    Texts  `msgpack:"x,omitempty"` // S3 user metadata
	// Implicit marks a folder made only to hold an S3 object. It goes when the
	// last thing in it is deleted over S3.
	Implicit bool `msgpack:"im,omitempty"`
	// Unlinked marks one that has no name: 1 for a file being built, 2 for one
	// that was removed. A removed one can still be read until it is purged.
	Unlinked uint8 `msgpack:"ul,omitempty"`
	// ChunkSize is what a file is cut in, and those made in a folder: 0 for the
	// cluster's own. It comes from the bucket and never changes.
	ChunkSize uint32 `msgpack:"cs,omitempty"`
	// Links is how many names a file has besides Parent and Name: see links.go.
	Links uint32 `msgpack:"ln,omitempty"`
	Rdev  uint64 `msgpack:"rd,omitempty"` // of a device: its major number << 32 | the minor one
	Atime int64  `msgpack:"at,omitempty"` // as somebody set it, 0: that of Mtime. Reading doesn't change it
	// Snap marks what belongs to snapshots, which nobody can change.
	Snap uint8 `msgpack:"sn,omitempty"`
	// Ver is the version's id, 0 for the one called "null": see versions.go.
	Ver  uint64      `msgpack:"vi,omitempty"`
	Lock *ObjectLock `msgpack:"ol,omitempty"`
	Tags Texts       `msgpack:"tg,omitempty"` // of S3, by which rules and policies go
}

const (
	Building uint8 = 1
	Removed  uint8 = 2 // one more once it is being purged
	// Kept marks an older version of an object. It can be read and not changed,
	// and Name is its whole path.
	Kept uint8 = 4
)

// Tag is the file's ETag: the one S3 stored, or one made from its version,
// which has a dash as S3's own do when they aren't an MD5.
func (i *Inode) Tag() string {
	if i.ETag != "" {
		return i.ETag
	}
	return fmt.Sprintf("%016x%016x-0", i.Ino, i.Version)
}

type Bucket struct {
	ID     uint32 `msgpack:"i"`
	Name   string `msgpack:"n"`
	Root   uint64 `msgpack:"r"`
	Copies int    `msgpack:"c"` // each chunk is on this many machines
	// WriteCopies is how many of them have it when a write is done: see Writes.
	WriteCopies int    `msgpack:"wc,omitempty"`
	Created     int64  `msgpack:"t"`
	FileMode    uint32 `msgpack:"fm"` // of files and folders made over S3
	DirMode     uint32 `msgpack:"dm"`
	UID         uint32 `msgpack:"u"` // of the root folder
	GID         uint32 `msgpack:"g"`
	ChunkSize   uint32 `msgpack:"cs,omitempty"` // 0 for the cluster's
	// Groups say on which disks the copies belong; none for any.
	Groups  []Group       `msgpack:"gs,omitempty"`
	Archive *Archiving    `msgpack:"id,omitempty"` // for chunks written long ago
	Snaps   *Snapshotting `msgpack:"sn,omitempty"`
	// Quota is how many bytes its files may have, each counted once however many
	// copies there are, and 0 for any. Snapshots don't count.
	// Older versions of objects do.
	Quota uint64 `msgpack:"q,omitempty"`
	// Posix has S3 and the web UI go by owner, group and mode of files, see Who.
	// Without it a user's right to the bucket is enough there.
	Posix bool `msgpack:"px,omitempty"`
	// Versioning is Unversioned, Versioned or Suspended.
	Versioning uint8     `msgpack:"vs,omitempty"`
	Lock       *LockRule `msgpack:"ol,omitempty"` // set if objects can be locked, which nobody can undo
	LifeRules  int       `msgpack:"lr,omitempty"` // how many there are: see lifecycle.go
	Policy     bool      `msgpack:"po,omitempty"` // it has one: see bucketpolicy.go

	// Filled when read.
	Files int64 `msgpack:"f,omitempty"`
	Bytes int64 `msgpack:"b,omitempty"`
	// Older versions of objects, which Files and Bytes don't have.
	OldVersions int64 `msgpack:"vn,omitempty"`
	OldBytes    int64 `msgpack:"vb,omitempty"`
}

// DefaultWriteCopies is for buckets that are made without saying. It is given in
// the command: in the state 0 stands for all copies.
const DefaultWriteCopies = 2

// Writes is how many machines have a chunk before a change that uses it counts.
// The master has the others make their copies after that.
func (b *Bucket) Writes() int {
	if b.WriteCopies == 0 {
		return b.Copies
	}
	return min(b.WriteCopies, b.Copies)
}

// Copy is one stored copy of a chunk.
type Copy struct {
	Server string `msgpack:"s"`
	Disk   string `msgpack:"d"`
	Stamp  Stamp  `msgpack:"t"`
}

type Use struct {
	Bucket uint32 `msgpack:"b"`
	N      uint64 `msgpack:"n"`
	// At is when a file of the bucket was last written with it, in Unix seconds,
	// 0 for before that was noted. Copying a file isn't writing.
	At int64 `msgpack:"a,omitempty"`
}

// Chunk is what is known of one chunk. A chunk with no record isn't stored, as
// far as anybody may rely on.
type Chunk struct {
	Hash   Hash   `msgpack:"-"`
	Size   uint32 `msgpack:"s"`
	Uses   []Use  `msgpack:"u"` // by bucket, in order of its number
	Copies []Copy `msgpack:"c"`
	Unused int64  `msgpack:"z,omitempty"` // since when nothing uses it, 0 while something does
}

func (c *Chunk) Used() bool { return len(c.Uses) > 0 }

// Condemned is a copy that is to be deleted. No request can rely on it again.
type Condemned struct {
	Server string `msgpack:"-"`
	Stamp  Stamp  `msgpack:"-"`
	Hash   Hash   `msgpack:"h"`
	Disk   string `msgpack:"d"`
	At     int64  `msgpack:"t"`
	// Size of the chunk, where known: what evening out the disks may count as
	// on its way off the disk. 0 for one condemned by 0.1.0.
	Size uint32 `msgpack:"z,omitempty"`
}

type Disk struct {
	ID   string `msgpack:"i"`
	Path string `msgpack:"p"`
}

// Server is a chunk server as it last registered.
type Server struct {
	ID      string `msgpack:"i"`
	Machine string `msgpack:"m"` // copies are kept on different ones
	Addr    string `msgpack:"a"`
	Disks   []Disk `msgpack:"d"`
	// Instance is the last run of it whose copies were compared with the
	// records. Copies on a later one may have been lost in a power failure.
	Instance string `msgpack:"n,omitempty"`
	// Draining: its copies are to be made elsewhere, and none put on it.
	Draining bool `msgpack:"dr,omitempty"`
	// DrainDisks are the ids of disks whose copies are to move elsewhere, and
	// that get no new ones.
	DrainDisks []string `msgpack:"dd,omitempty"`
	// Tags of all its disks, and of single ones by id.
	Tags     []string `msgpack:"tg,omitempty"`
	DiskTags Lists    `msgpack:"dt,omitempty"`
}

type Grant struct {
	Bucket string `msgpack:"b" json:"bucket"` // a name, or "*" for all
	Write  bool   `msgpack:"w" json:"write"`
}

// User is somebody, or a program, with all that they may do: in S3, in the web UI,
// and with the token, which is a key of theirs for mounts.
type User struct {
	Name   string  `msgpack:"n"`
	Key    string  `msgpack:"k"` // access key
	Secret []byte  `msgpack:"s"` // encrypted
	Admin  bool    `msgpack:"a"` // may do anything, and make and delete buckets
	Grants []Grant `msgpack:"r"` // over S3
	// Mounts are the buckets that their token is for, with mounts and NFS servers.
	Mounts []Grant `msgpack:"mg,omitempty"`

	// UID and GIDs are who they are to files, see Who. Neither is needed.
	UID  uint32   `msgpack:"id,omitempty"`
	GIDs []uint32 `msgpack:"gs,omitempty"`

	// UI is what they may do in the web UI: nothing, UIRead or UIWrite. For that
	// they need a password, and a name that is nobody else's.
	UI       string `msgpack:"w,omitempty"`
	Password []byte `msgpack:"p,omitempty"` // see HashPassword
	Since    int64  `msgpack:"c,omitempty"` // when it was set, which ends what was signed in before

	// Control is whether their token may also look after the cluster, on the
	// command line. A token has it from when it is made, and ends when it is taken
	// away.
	Control bool `msgpack:"ct,omitempty"`

	// API is whether they may use the API of the web UI servers, for what they may
	// do in the web UI. APIToken is the hash of what they sign in with there.
	API      bool   `msgpack:"ap,omitempty"`
	APIToken []byte `msgpack:"ak,omitempty"` // see HashAPIToken

	// Token is only in answers: what the user's token is for, TokenMount or
	// TokenControl, or "" if there is none.
	Token string `msgpack:"t,omitempty"`
}

const (
	UIRead  = "read"
	UIWrite = "write"

	TokenMount   = "mount"
	TokenControl = "control"
)

// May says whether the user can read or write a bucket over S3.
func (u *User) May(bucket string, write bool) bool {
	return u.Admin || slices.ContainsFunc(u.Grants, func(g Grant) bool { return g.on(bucket) && (g.Write || !write) })
}

// MayMount says whether the user can read a bucket with a token.
func (u *User) MayMount(bucket string) bool {
	return u.Admin || slices.ContainsFunc(u.Mounts, func(g Grant) bool { return g.on(bucket) })
}

// UsesS3 says whether the S3 keys are good for anything.
func (u *User) UsesS3() bool { return u.Admin || len(u.Grants) > 0 }

// UsesToken says whether a token would be good for anything.
func (u *User) UsesToken() bool { return u.Admin || u.Control || len(u.Mounts) > 0 }

// Session is one run of an S3, NFS or UI server.
type Session struct {
	ID      uint64 `msgpack:"i"`
	Gateway string `msgpack:"g"` // stays the same when that server restarts
	Kind    string `msgpack:"k"`
	Renewed int64  `msgpack:"r"`
	Done    uint64 `msgpack:"d"` // every answer up to this one has arrived
	// Key is the id of the key that opened it, "" for the cluster key. Nobody with
	// another key can use it.
	Key string `msgpack:"y,omitempty"`
}

// name is what a later session of the same gateway is known by. A gateway can't
// end one that was opened with another key.
func (s *Session) name() []byte {
	if s.Key == "" {
		return key(kGateway, []byte(s.Gateway))
	}
	return key(kGateway, []byte(s.Key+"\x00"+s.Gateway))
}

// Lock is a byte range lock. End is the first byte after it.
type Lock struct {
	Session   uint64 `msgpack:"s"`
	Client    string `msgpack:"c"`
	Owner     string `msgpack:"o"`
	Start     uint64 `msgpack:"a"`
	End       uint64 `msgpack:"b"`
	Exclusive bool   `msgpack:"x"`
	// Kept, when not 0, is of the whole file: its session gives out the file's
	// locks by itself, and tells nobody which. It is the log entry by which that
	// began. See TakeLock.
	Kept uint64 `msgpack:"k,omitempty"`
}

type Part struct {
	N    int    `msgpack:"n"`
	Ino  uint64 `msgpack:"i"`
	Size uint64 `msgpack:"s"`
	ETag string `msgpack:"e"`
	At   int64  `msgpack:"t"`
}

// Upload is an S3 multipart upload.
type Upload struct {
	ID     string      `msgpack:"i"`
	Bucket uint32      `msgpack:"b"`
	Path   string      `msgpack:"p"`
	Type   string      `msgpack:"y,omitempty"`
	Meta   Texts       `msgpack:"x,omitempty"`
	At     int64       `msgpack:"t"`
	User   string      `msgpack:"u,omitempty"`
	Key    string      `msgpack:"k,omitempty"` // of that user
	Tags   Texts       `msgpack:"tg,omitempty"`
	Lock   *ObjectLock `msgpack:"ol,omitempty"`
}

// Piece is a chunk at its place in a file. A piece missing from a file reads as
// zeros, and so do bytes after a chunk's end that are within the file.
//
// Small changes made since are Layers on top of it, so that a few bytes can be
// changed without storing the whole chunk again. Size 0 means that there are
// only layers.
type Piece struct {
	Idx    uint64  `msgpack:"i"`
	Hash   Hash    `msgpack:"h"`
	Size   uint32  `msgpack:"s"`
	Layers []Layer `msgpack:"l,omitempty"` // later ones win
	// Stamp is when it got its first layer, 0 without any. What is below the
	// layers is only replaced with a new stamp, or by nothing.
	Stamp uint64 `msgpack:"t,omitempty"`
}

// Info is about the cluster as a whole.
type Info struct {
	ChunkSize uint32 `msgpack:"c"`
	NextIno   uint64 `msgpack:"n"`
	NextID    uint64 `msgpack:"b"` // buckets and sessions
	Now       int64  `msgpack:"t"` // the log's own time, which only goes forward
	// Rescued is when this was made from a copy of the metadata, and CopyAt when
	// that was made. Uploads allowed before Rescued don't count.
	Rescued int64 `msgpack:"r,omitempty"`
	CopyAt  int64 `msgpack:"ra,omitempty"`
	// Unfilled is how many folders are still to get what they are like: like.go.
	Unfilled uint64 `msgpack:"uf,omitempty"`
	// Kept is how many of them are in snapshots, and are left like that.
	Kept uint64 `msgpack:"uk,omitempty"`
	// Journals is how many files have one.
	Journals uint64 `msgpack:"j,omitempty"`
	// Level is the version (its second number) that all masters and chunk servers
	// had reached when it was raised. What the version before can't deal with is
	// only done from then on. See package version.
	Level int `msgpack:"lv,omitempty"`
	// LastVersion is the last id that was given to a version of an object.
	LastVersion uint64 `msgpack:"xv,omitempty"`
	// Maintenance: disks aren't evened out, and no copies are made for servers and
	// disks that are down.
	Maintenance bool `msgpack:"mt,omitempty"`
}

// Timing is how long things take to be given up. It is kept in the state, so all
// masters judge alike. The active one sets it to what its configuration has.
type Timing struct {
	Ticket  int64 `msgpack:"t"` // an upload has to be used within
	Unused  int64 `msgpack:"u"` // an unused chunk is kept for
	Session int64 `msgpack:"s"` // a session lasts without renewal
	Removed int64 `msgpack:"r"` // a removed file can still be read for
	Build   int64 `msgpack:"b"` // a file being built is kept without progress
}
