package meta

// Command is one entry of the log. Requests from S3, NFS and UI servers have a
// session and a number, by which asking again returns the first answer.
type Command struct {
	Op      string `msgpack:"o"`
	Session uint64 `msgpack:"s,omitempty"`
	Seq     uint64 `msgpack:"q,omitempty"`
	Done    uint64 `msgpack:"d,omitempty"` // answers up to this one have arrived
	Now     int64  `msgpack:"t"`           // set by the active master
	Watcher uint64 `msgpack:"w,omitempty"` // who asks, if it is one; not in the log
	// Rely are chunks the change uses without having uploaded them now. The
	// active master sees first that enough copies are there. Not in the log.
	Rely *Rely `msgpack:"y,omitempty"`
	// Hold asks to hold the folder that this makes, or that "hold" names, and
	// is the number by which the watcher knows it: see package watch. Not in
	// the log.
	Hold uint64 `msgpack:"h,omitempty"`
	// Again says that it may have been made before, and only the answer be missing.
	// Then it isn't refused for lack of room. Not in the log.
	Again bool   `msgpack:"g,omitempty"`
	Body  []byte `msgpack:"b"`
}

type Rely struct {
	Bucket uint32 `msgpack:"b"`
	Hashes []Hash `msgpack:"h"`
}

// Reply is what applying a command returned.
type Reply struct {
	Err  *Error `msgpack:"e,omitempty"`
	Body []byte `msgpack:"b,omitempty"`
	// Index is the entry that made the change, 0 when that was at an earlier
	// attempt. Changes is what it changed of what gateways keep in memory.
	Index   uint64   `msgpack:"n,omitempty"`
	Changes []Change `msgpack:"w,omitempty"`
	Held    bool     `msgpack:"h,omitempty"` // as asked for
	// News is what the client hasn't heard of yet, with an answer that it mustn't
	// go by anything older after: see package watch. Not in the log.
	News []Touched `msgpack:"nw,omitempty"`
}

// MaxAnswers is how many requests of a session may be asked for from the first
// on that has no answer yet. So many answers are kept for it at most. A client
// waits before it asks for more: see client.Do.
const MaxAnswers = 100_000

// maxID is how long an upload's id and an ETag can be. S3 servers make them of
// some 40 bytes.
const maxID = 128

// Change is a new value, or none for what was removed.
type Change struct {
	Key []byte `msgpack:"k"`
	Val []byte `msgpack:"v,omitempty"`
}

// Touched are the keys changed by one entry. All stands for any.
type Touched struct {
	Index  uint64   `msgpack:"i"`
	Keys   [][]byte `msgpack:"k,omitempty"`
	All    bool     `msgpack:"a,omitempty"`
	Keyed  bool     `msgpack:"-"` // only for watchers that have a key of their own
	By     uint64   `msgpack:"-"` // the session that made it, which its answer tells
	Ended  uint64   `msgpack:"-"` // the session that did, which kept the locks of KeyLock
	bucket uint32   // they are all in, 0 if it isn't one
}

// Receipt proves that a chunk server stored a copy.
type Receipt struct {
	Hash Hash `msgpack:"h"`
	Copy Copy `msgpack:"c"`
	// Size is that of the chunk, and At when it was stored, by the log's time as
	// far as the chunk server knows it. Proof is made from all of this with a key
	// that only the masters and that chunk server have. Whoever has the cluster key
	// needs none, as it could make them itself.
	Size  uint32 `msgpack:"s,omitempty"`
	At    int64  `msgpack:"a,omitempty"`
	Proof []byte `msgpack:"p,omitempty"`
}

// Attrs are changes to a file's attributes; nil leaves one as it is.
type Attrs struct {
	Mode  *uint32 `msgpack:"m,omitempty"`
	UID   *uint32 `msgpack:"u,omitempty"`
	GID   *uint32 `msgpack:"g,omitempty"`
	Mtime *int64  `msgpack:"t,omitempty"`
	Atime *int64  `msgpack:"at,omitempty"`
	Type  *string `msgpack:"y,omitempty"`
	Meta  Texts   `msgpack:"x"` // replaces all, when not nil
}

type (
	Init struct { // makes the cluster, once
		ChunkSize uint32 `msgpack:"c"`
		Timing    Timing `msgpack:"t"`
	}
	SetTiming    struct{ Timing Timing }
	CreateBucket struct {
		Name   string `msgpack:"n"`
		Copies int    `msgpack:"c"`
		// WriteCopies: 0 for all of them.
		WriteCopies int    `msgpack:"wc,omitempty"`
		FileMode    uint32 `msgpack:"fm"`
		DirMode     uint32 `msgpack:"dm"`
		UID         uint32 `msgpack:"u"`
		GID         uint32 `msgpack:"g"`
		// ChunkSize is what its files are cut in, 0 for the cluster's. It can't be
		// changed later.
		ChunkSize uint32 `msgpack:"cs,omitempty"`
		// Groups, instead of Copies, say where they belong as well.
		Groups  []Group    `msgpack:"gs,omitempty"`
		Archive *Archiving `msgpack:"id,omitempty"`
		Quota   uint64     `msgpack:"q,omitempty"`
		Posix   bool       `msgpack:"px,omitempty"`
		// Lock has objects in it be lockable, for which it keeps versions.
		Versioned bool `msgpack:"vs,omitempty"`
		Lock      bool `msgpack:"ol,omitempty"`
	} // Bucket
	UpdateBucket struct { // what is 0 or nil stays as it is
		Name        string     `msgpack:"n"`
		Copies      int        `msgpack:"c"` // on any disks
		WriteCopies int        `msgpack:"wc,omitempty"`
		Groups      []Group    `msgpack:"gs,omitempty"`
		Archive     *Archiving `msgpack:"id,omitempty"` // with no groups for none
		Quota       *uint64    `msgpack:"q,omitempty"`  // 0 for none
		Posix       *bool      `msgpack:"px,omitempty"`
	} // Bucket
	DeleteBucket struct {
		Name string `msgpack:"n"`
	}

	// Make makes a file, folder or link in a folder. It fails with Exists when
	// the name is taken, but returns what is there if that was made with the
	// same Verf, for NFS clients that ask again.
	Make struct {
		Parent uint64 `msgpack:"p"`
		Name   string `msgpack:"n"`
		Kind   Kind   `msgpack:"k"`
		Mode   uint32 `msgpack:"m"`
		UID    uint32 `msgpack:"u"`
		GID    uint32 `msgpack:"g"`
		Target string `msgpack:"t,omitempty"`
		Rdev   uint64 `msgpack:"rd,omitempty"` // of a device
		Verf   string `msgpack:"v,omitempty"`
		// Ino is its number, one of those had by "inos". Asked for again, what
		// has it already is returned.
		Ino uint64 `msgpack:"i,omitempty"`
		// Replace is the file it takes the place of, if that still has the name.
		Replace uint64 `msgpack:"o,omitempty"`
		// The rest is for a file made with its content.
		Mtime    *int64    `msgpack:"mt,omitempty"`
		Atime    *int64    `msgpack:"at,omitempty"`
		Swaps    []Swap    `msgpack:"w,omitempty"`
		Receipts []Receipt `msgpack:"r,omitempty"`
		Ticket   int64     `msgpack:"tk,omitempty"`
		Touched  int64     `msgpack:"pt,omitempty"` // see Remove
		Shown    int64     `msgpack:"ct,omitempty"` // see Patch
	} // Inode
	// Link gives a file one more name, in a folder of the same bucket.
	Link struct {
		Ino    uint64 `msgpack:"i"`
		Parent uint64 `msgpack:"p"`
		Name   string `msgpack:"n"`
	} // Inode
	// Inos sets numbers aside for files to be made: Count from First on.
	Inos struct {
		Count uint64 `msgpack:"n"`
	} // FirstIno
	FirstIno struct {
		First uint64 `msgpack:"f"`
	}
	// Hold makes everybody forget what is in a folder.
	Hold struct {
		Dir uint64 `msgpack:"d"`
	} // Inode

	SetAttr struct {
		Ino   uint64 `msgpack:"i"`
		Attrs Attrs  `msgpack:"a"`
		// IfVersion, when not 0, refuses with Changed if the file has another.
		IfVersion uint64 `msgpack:"v,omitempty"`
		// By is who puts the file there anew with these, as an S3 copy to itself does.
		By    *Who  `msgpack:"by,omitempty"`
		Shown int64 `msgpack:"ct,omitempty"` // see Patch
	} // Inode

	// Swap replaces one piece of a file if it still is the one expected.
	Swap struct {
		Idx uint64 `msgpack:"i"`
		// Old is the ID of the piece the new one was made from, zero for none.
		Old Hash `msgpack:"o"`
		// New is the chunk to put there; Size 0 makes a hole.
		New  Hash   `msgpack:"n"`
		Size uint32 `msgpack:"s"`
		// Layers to have on it: only for pieces copied from another file.
		Layers []Layer `msgpack:"l,omitempty"`
	}
	// Fold replaces what a piece had when its stamp was Stamp and the last layer's
	// Seq was Upto by a chunk with the same content.
	Fold struct {
		Ino      uint64    `msgpack:"i"`
		Idx      uint64    `msgpack:"x"`
		Stamp    uint64    `msgpack:"t"`
		Upto     uint64    `msgpack:"u"`
		New      Hash      `msgpack:"n"`
		Size     uint32    `msgpack:"s"`
		Receipts []Receipt `msgpack:"r"`
		Ticket   int64     `msgpack:"k"`
	}
	// Folded has the piece's new stamp, 0 if no layers are left.
	Folded struct {
		Stamp uint64 `msgpack:"t"`
	}
	// Add puts a changed part on a piece, whatever that is by then.
	Add struct {
		Idx   uint64 `msgpack:"i"`
		Layer `msgpack:"l"`
	}
	// Patch changes parts of a file, all or nothing. At most MaxPieces swaps.
	Patch struct {
		Ino      uint64    `msgpack:"i"`
		Swaps    []Swap    `msgpack:"w"`
		Adds     []Add     `msgpack:"ad,omitempty"` // to other pieces than those, by index
		Receipts []Receipt `msgpack:"r"`
		Ticket   int64     `msgpack:"k"` // when the receipts' uploads were allowed
		// GrowTo makes the file at least this long.
		GrowTo uint64 `msgpack:"g,omitempty"`
		Mtime  int64  `msgpack:"t,omitempty"`
		Attrs  *Attrs `msgpack:"a,omitempty"` // to set with it
		// By is for what is in the file's journal.
		By *ByJournal `msgpack:"j,omitempty"`
		// Shown is when the file changed (its ctime), for a mount that has shown that
		// before it saved the change. 0 is now.
		Shown int64 `msgpack:"ct,omitempty"`
	} // Inode
	// Truncate sets a file's size. Pieces wholly beyond it go. When there are
	// more than fit in one entry the size becomes something in between and
	// More is returned: ask again. The caller has replaced the last piece first
	// if the new size is inside it (Last does so in the same entry).
	Truncate struct {
		Ino      uint64    `msgpack:"i"`
		Size     uint64    `msgpack:"s"`
		Last     *Swap     `msgpack:"l,omitempty"`
		Receipts []Receipt `msgpack:"r"`
		Ticket   int64     `msgpack:"k"`
		Mtime    int64     `msgpack:"t,omitempty"`
	} // Truncated

	// Build makes a file with no name yet, to be filled by Patch.
	Build struct {
		Bucket string `msgpack:"b"`
	} // Inode
	Discard struct { // a file from Build
		Ino uint64 `msgpack:"i"`
	}

	// PutObject gives a path a new file, making the folders above it, and
	// replaces what file is there. Either Ino, from Build, or Pieces.
	PutObject struct {
		Bucket string `msgpack:"b"`
		Path   string `msgpack:"p"` // ends in "/" for a folder
		// Parent is the folder it is put in, when Path is a name in that. Then it
		// takes the place of Replace, which is 0 if there is to be nothing.
		Parent  uint64 `msgpack:"pi,omitempty"`
		Replace uint64 `msgpack:"o,omitempty"`
		If      *Perm  `msgpack:"if,omitempty"` // of Parent

		Ino      uint64    `msgpack:"i,omitempty"`
		Pieces   []Piece   `msgpack:"c,omitempty"`
		Size     uint64    `msgpack:"s"`
		Receipts []Receipt `msgpack:"r,omitempty"`
		Ticket   int64     `msgpack:"k,omitempty"`
		ETag     string    `msgpack:"e"`
		Attrs    Attrs     `msgpack:"a"`
		// UID and GID own it when Attrs doesn't say and it is new.
		UID uint32 `msgpack:"u"`
		GID uint32 `msgpack:"g"`
		// Inherit has it, and the folders made for it, belong to whoever the
		// folder it is put in belongs to, whatever UID and GID are.
		Inherit bool `msgpack:"in,omitempty"`
		// By is who it is for. Then what is new is theirs.
		By *Who `msgpack:"by,omitempty"`

		IfAbsent bool   `msgpack:"ia,omitempty"`
		IfMatch  string `msgpack:"im,omitempty"` // its Tag
		Upload   string `msgpack:"up,omitempty"` // multipart upload this ends

		// With Parent it is as a mount puts it, and no version of what was there is
		// kept, unless Keep is set.
		Keep bool        `msgpack:"kp,omitempty"`
		Tags Texts       `msgpack:"tg,omitempty"`
		Lock *ObjectLock `msgpack:"ol,omitempty"` // nil for what the bucket has as its rule
	} // Inode

	Remove struct { // by name, as NFS does
		Parent uint64 `msgpack:"p"`
		Name   string `msgpack:"n"`
		Dir    bool   `msgpack:"d"`            // rmdir: NotDir for anything else, and the other way around
		Ino    uint64 `msgpack:"i,omitempty"`  // Changed for another than this, unless 0
		If     *Perm  `msgpack:"if,omitempty"` // of Parent
		// Changed for a file that isn't of this version any more, unless 0.
		Version uint64 `msgpack:"v,omitempty"`
		// Touched is when the content of Parent changed, for a mount that has shown
		// that time already. 0 is for now.
		Touched int64 `msgpack:"pt,omitempty"`
	}
	// RemoveMany removes in this order, each as Remove does. One that is refused
	// doesn't keep the others. The answer is a []Code.
	RemoveMany struct {
		Items []Remove `msgpack:"i"`
	}
	// Perm is who may do what with a file or folder. A request that has one is
	// Denied if it isn't the same any more: who asked was allowed by that.
	Perm struct {
		Mode uint32 `msgpack:"m"`
		UID  uint32 `msgpack:"u"`
		GID  uint32 `msgpack:"g"`
	}
	RemoveObject struct { // by path, as S3 does. No error when it isn't there
		Bucket  string `msgpack:"b"`
		Path    string `msgpack:"p"`
		IfMatch string `msgpack:"im,omitempty"`
		By      *Who   `msgpack:"by,omitempty"`
		// Version is the one to delete for good. Without, a bucket that keeps
		// versions gets a delete marker.
		Version string `msgpack:"v,omitempty"`
		Bypass  bool   `msgpack:"bp,omitempty"` // of a lock in governance mode
	} // Gone, in a bucket that keeps versions
	// DropVersions deletes older versions and delete markers of all paths that
	// begin with Prefix, some at a time, but for those that are locked.
	DropVersions struct {
		Bucket string `msgpack:"b"`
		Prefix string `msgpack:"p"`
		After  []byte `msgpack:"a,omitempty"` // as the answer before said
	} // VersionsDropped
	VersionsDropped struct {
		Deleted int    `msgpack:"d"`
		Locked  int    `msgpack:"l,omitempty"`
		After   []byte `msgpack:"a,omitempty"`
		More    bool   `msgpack:"m,omitempty"`
	}
	// SetObjects changes what a bucket does with objects over S3. What is nil
	// stays as it is.
	SetObjects struct {
		Bucket     string    `msgpack:"b"`
		Versioning *uint8    `msgpack:"vs,omitempty"`
		Lock       *LockRule `msgpack:"ol,omitempty"`
	} // Bucket
	// MarkObject changes what an object, or one version of it, has besides its
	// content and metadata. What is nil stays.
	MarkObject struct {
		Bucket  string `msgpack:"b"`
		Path    string `msgpack:"p"`
		Version string `msgpack:"v,omitempty"` // "" for the one that counts
		By      *Who   `msgpack:"by,omitempty"`
		// Tags replace all there are, if SetTags is set.
		SetTags bool  `msgpack:"st,omitempty"`
		Tags    Texts `msgpack:"tg,omitempty"`
		// Retain is until when, and how, or with neither for not any more.
		Retain *Retention `msgpack:"rt,omitempty"`
		Hold   *bool      `msgpack:"h,omitempty"`
		Bypass bool       `msgpack:"bp,omitempty"`
	} // Gone, with the version's id
	Rename struct {
		FromParent uint64 `msgpack:"fp"`
		FromName   string `msgpack:"fn"`
		ToParent   uint64 `msgpack:"tp"`
		ToName     string `msgpack:"tn"`
		// Attrs are to be set with it, if the file is Ino. Else it is Changed.
		Attrs *Attrs `msgpack:"a,omitempty"`
		Ino   uint64 `msgpack:"i,omitempty"`
		// Only is the one file that may be replaced: it Exists if another has the
		// name. 0 is for any.
		Only    uint64 `msgpack:"o,omitempty"`
		Touched int64  `msgpack:"pt,omitempty"` // as for Remove, of both folders
	} // Inode

	// CopyFiles makes files, folders and links that are like others, in the order
	// given. All or none of it is made in one entry, but for those the answer
	// names.
	CopyFiles struct {
		Items []CopyItem `msgpack:"i"` // at most MaxCopy
	} // Copied
	CopyItem struct {
		// Ino is the new one's number, had by "inos". It is made only once.
		// Without From, it is what is there and gets Attrs.
		Ino    uint64 `msgpack:"i"`
		Parent uint64 `msgpack:"p,omitempty"` // in the same bucket for all; can be an earlier item
		Name   string `msgpack:"n,omitempty"`
		// From is what it is like, in all but Attrs. Of a folder that doesn't
		// include what is in it. If Version isn't 0 and it has another, it is
		// Changed.
		From    uint64 `msgpack:"f,omitempty"`
		Version uint64 `msgpack:"v,omitempty"`
		// Replace is the file or link it takes the place of.
		Replace uint64 `msgpack:"o,omitempty"`
		Attrs   *Attrs `msgpack:"a,omitempty"`
		If      *Perm  `msgpack:"if,omitempty"` // of Parent, or without From of Ino
	}
	// Copied names the items that weren't made, with the reason.
	Copied struct {
		Not []NotCopied `msgpack:"n,omitempty"`
	}
	NotCopied struct {
		Item int  `msgpack:"i"`
		Code Code `msgpack:"c"`
	}

	// CopyPieces makes To, being built, share pieces of From.
	CopyPieces struct {
		From        uint64 `msgpack:"f"`
		FromVersion uint64 `msgpack:"fv"` // Changed if it has another
		FromIdx     uint64 `msgpack:"fi"`
		To          uint64 `msgpack:"t"`
		ToIdx       uint64 `msgpack:"ti"`
		Count       uint64 `msgpack:"n"` // of indexes, at most MaxPieces
	}

	StartUpload struct {
		ID     string      `msgpack:"i"`
		Bucket string      `msgpack:"b"`
		Path   string      `msgpack:"p"`
		Type   string      `msgpack:"y,omitempty"`
		Meta   Texts       `msgpack:"x,omitempty"`
		User   string      `msgpack:"u,omitempty"`
		Key    string      `msgpack:"k,omitempty"`
		By     *Who        `msgpack:"by,omitempty"`
		Tags   Texts       `msgpack:"tg,omitempty"`
		Lock   *ObjectLock `msgpack:"ol,omitempty"`
	}
	PutPart struct { // replaces an earlier part of that number
		Upload string `msgpack:"u"`
		Part   Part   `msgpack:"p"` // Ino is from Build
	}
	EndUpload struct { // abort
		ID string `msgpack:"i"`
	}

	OpenSession struct { // ends an earlier one of the same Gateway
		Gateway string `msgpack:"g"`
		Kind    string `msgpack:"k"`
		Key     string `msgpack:"y,omitempty"` // set by the active master: see Session
	} // Session
	RenewSession struct {
		ID uint64 `msgpack:"i"`
	}
	EndSession struct {
		ID uint64 `msgpack:"i"`
		// Renewed, when not 0, ends it only if it wasn't renewed since.
		Renewed int64 `msgpack:"r,omitempty"`
	}

	TakeLock struct {
		Ino  uint64 `msgpack:"i"`
		Lock Lock   `msgpack:"l"` // its session is the request's
		// Keep asks to keep all locks of the file, which is granted when no other
		// session has any: from then on they are this session's to give, until it
		// gives them back with GiveLocks or ends. If it keeps them already the lock
		// isn't recorded. Without a lock (all 0) it only asks whether it does.
		Keep bool `msgpack:"k,omitempty"`
	}
	LockTaken struct {
		Kept uint64 `msgpack:"k,omitempty"` // as in Lock
		// Locks are those the session had on the file when that began. What
		// became of them since only the session knows.
		Locks []Lock `msgpack:"l,omitempty"`
	}
	// GiveLocks is for a session that keeps the locks of a file no longer. These
	// are the ones it has given out and not got back. Kept is which time it means:
	// one that arrives late mustn't end a later one.
	GiveLocks struct {
		Ino   uint64 `msgpack:"i"`
		Kept  uint64 `msgpack:"k"`
		Locks []Lock `msgpack:"l,omitempty"`
	}
	DropLock struct {
		Ino  uint64 `msgpack:"i"`
		Lock Lock   `msgpack:"l"`
	}
	// DropLocks drops every lock of a client, or of one of its owners.
	DropLocks struct {
		Client string `msgpack:"c"`
		Owner  string `msgpack:"o"`
		All    bool   `msgpack:"a"` // of all its owners
	}

	PutUser struct {
		User User `msgpack:"u"`
		// Was is set when a user changes their own password: the hash of the one
		// before. Then only the password is changed, if it is still that one.
		Was []byte `msgpack:"w,omitempty"`
		// Rehash says that it is the same password, hashed in another way: they stay
		// signed in. Masters know it since version 0.13.
		Rehash bool `msgpack:"h,omitempty"`
	}
	DeleteUser struct {
		Key string `msgpack:"k"`
	}

	// Promote has the content of files count as written now, from piece From of
	// the first on, as far as one entry goes.
	Promote struct {
		Inos []uint64 `msgpack:"i"`
		From uint64   `msgpack:"f,omitempty"`
	}
	// Promoted says how many files are done, and where to go on in the next.
	Promoted struct {
		Files  int
		From   uint64
		Hashes []Hash // that belong elsewhere now
	}

	// The rest come from the active master itself.
	PutServer struct {
		Server Server `msgpack:"s"`
	}
	DrainServer struct {
		ID    string `msgpack:"i"`
		Drain bool   `msgpack:"d"`
		// Disk, by id or folder, to drain only that one.
		Disk string `msgpack:"k,omitempty"`
	}
	// SetMaintenance stops copying for what is down and evening out the disks,
	// until it is over.
	SetMaintenance struct {
		On bool `msgpack:"o"`
	}
	// TagServer gives tags to a server, or to one of its disks, by id or folder.
	TagServer struct {
		ID     string   `msgpack:"i"`
		Disk   string   `msgpack:"k,omitempty"`
		Add    []string `msgpack:"a,omitempty"`
		Remove []string `msgpack:"r,omitempty"`
	}
	ForgetServer struct { // only one with no copies left
		ID string `msgpack:"i"`
	}
	AddCopies struct {
		Copies []Receipt `msgpack:"c"`
		// Instead are copies that go for these, on the same machine.
		Instead []Stamp `msgpack:"i,omitempty"`
	}
	// LoseCopies strikes off copies found to be gone.
	LoseCopies struct {
		Copies []Receipt `msgpack:"c"`
	}
	// Condemn marks copies of chunks for deletion if enough others stay.
	Condemn struct {
		Items []CondemnItem `msgpack:"c"`
	} // Condemned count
	CondemnItem struct {
		Hash  Hash    `msgpack:"h"`
		Drop  Stamp   `msgpack:"d"`
		Keep  []Stamp `msgpack:"k"` // just read and found good
		Bad   bool    `msgpack:"b"` // Drop is damaged: one good copy to keep is enough
		Extra bool    `msgpack:"x"`
	}
	CondemnUnused struct { // chunks nothing uses, with all their copies
		Hashes []Hash `msgpack:"h"`
	}
	// CondemnLeftovers marks copies no chunk's record has.
	CondemnLeftovers struct {
		Copies []Receipt `msgpack:"c"`
	}
	Deleted struct { // copies that were condemned and are gone
		Copies []Receipt `msgpack:"c"`
	}
	Purge struct { // drops some of a removed file's pieces, and at last the file
		Ino uint64 `msgpack:"i"`
		// Others, as far as MaxPieces go. What isn't to be purged is passed over.
		Also []uint64 `msgpack:"a,omitempty"`
	}
)

// Patched is the answer to a Patch.
type Patched struct {
	Inode  Inode     `msgpack:"i"`
	Was    uint64    `msgpack:"w"` // Inode.Data before it
	Layers []Layered `msgpack:"l,omitempty"`
}

// Layered is how many layers a piece has, and the bytes in them.
type Layered struct {
	Idx   uint64 `msgpack:"i"`
	N     int    `msgpack:"n"`
	Bytes uint64 `msgpack:"b"`
}

type Truncated struct {
	Inode Inode `msgpack:"i"`
	More  bool  `msgpack:"m"`
}

// MaxPieces is the most pieces of a file one entry changes.
const MaxPieces = 1000

// MaxCopy is the most items of a CopyFiles.
const MaxCopy = 500

// MaxRemoves is the most items of a RemoveMany.
const MaxRemoves = 500

func Encode(v any) []byte {
	b, err := marshal(v)
	if err != nil {
		panic(err) // only for types that can't be encoded at all
	}
	return b
}

func Decode(b []byte, v any) error { return unmarshal(b, v) }

// NewCommand makes a command of a body, whose type names the operation.
func NewCommand(op string, body any) *Command { return &Command{Op: op, Body: Encode(body)} }
