package wire

import (
	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

type (
	// Hello is what a chunk server tells the active master every few seconds.
	// /master/hello -> Welcome
	Hello struct {
		Server   meta.Server
		Instance string // another one each time the process starts
		Disks    []meta.DiskStatus
		// Second is its address on the storage network, if it is on one.
		Second  string
		Traffic meta.Traffic
		KeysSum []byte // of the keys it knows, see meta.Keys
		// Version it runs, and the time by its clock, Unix ns.
		Version string `msgpack:",omitempty"`
		Clock   int64  `msgpack:",omitempty"`
	}
	Welcome struct {
		Epoch uint64
		// Draining are the disks of the server that are to get no new chunks.
		Draining []string
		// Keys are the ids of all that are good, if the server has others.
		Keys *GoodKeys
		// ReceiptKey is for its receipts, and Now the log's time: see meta.Receipt.
		ReceiptKey []byte
		Now        int64
		// Second has the addresses on the storage network of the masters and the
		// other chunk servers that are on it, by the public one. Only a server that
		// is on it too is told.
		Second map[string]string `msgpack:",omitempty"`
	}
	GoodKeys struct{ IDs []string }

	// ChangeMasters adds a master, or removes one by name. While a new one is
	// catching up the answer says how far behind it is, and to ask again.
	// /master/change -> ChangedMasters
	ChangeMasters struct {
		Add    Peer
		Remove string
	}
	ChangedMasters struct {
		Done   bool
		Behind uint64
	}

	// Checked is one master's state in short: with the same index the sums are
	// the same. Problems are contradictions in it. /master/check
	Checked struct {
		Index    uint64
		Sum      string
		Problems []string
	}

	// Settled answers /master/settle: the active master has taken in the journals
	// there were. What they had is in the log up to At.
	Settled struct {
		At   uint64
		Left int // files whose journals couldn't be taken in
	}

	// QDamaged asks the active master which files can't be read now, as no chunk
	// server that is up has some chunk of theirs. /master/damaged -> Damaged
	QDamaged struct{ Max int }
	Damaged  struct {
		Paths     []string // up to Max
		Files     int      // in all
		Down      []string // chunk servers
		Unchecked []string // that weren't compared with the records yet
		// After a rescue: when it was, when the copy was made, and the chunks that
		// aren't in it.
		Rescued, CopyAt       int64
		Unknown, UnknownBytes uint64
		KeptUntil             int64
	}

	// CopyFile is a copy of the metadata that a chunk server keeps for a rescue.
	// GET /copies -> []CopyFile
	CopyFile struct {
		Name string
		Size int64
	}

	// The rest are requests to chunk servers. Those that change something carry
	// the epoch of the master asking, and are refused from an old one.

	// ListChunks asks what a disk has, in order of hash. /chunks/list -> ChunkList
	ListChunks struct {
		Disk  string
		After meta.Hash
		Max   int
	}
	ChunkList struct {
		Items []chunkstore.Info
	}

	// Verify reads copies and says what is wrong. /chunks/verify -> Verified
	Verify struct {
		Items []Item
		// Look only sees whether the copy is listed, without reading it.
		Look bool
		// Sync first makes all that is stored on the disks of these durable. The
		// answer has Synced if that was done.
		Sync bool
		// Prove asks for a receipt for each that is good.
		Prove bool
	}
	Item struct {
		Hash meta.Hash
		Copy meta.Copy
	}
	Verified struct {
		States   []CopyState
		Synced   bool
		Receipts []meta.Receipt
	}

	// DeleteChunks deletes condemned copies. /chunks/delete -> Verified, with
	// Missing for those that are gone.
	DeleteChunks struct {
		Epoch uint64
		Items []Item
	}
	// Pull has a chunk server fetch a chunk from another. /chunks/pull -> meta.Receipt
	Pull struct {
		Epoch uint64
		Hash  meta.Hash
		From  []meta.Address
		Soon  bool // it was just written: don't let everything else go first
		// Disk to store it on, "" for any.
		Disk string
	}
	// Journals is about one file's journal: Do is "create", "seal", "read" what
	// comes after a change, or "drop". /journals -> JournalAnswer
	Journals struct {
		Epoch uint64
		Do    string
		ID    meta.JournalID
		After uint64
	}
	JournalAnswer struct {
		State   JournalState
		Changes []JournalChange
	}
)

type CopyState uint8

const (
	Unsure  CopyState = iota // the disk can't be read
	Good                     //
	Missing                  // the disk works and doesn't have it
	Corrupt                  //
)

// JournalState is what a chunk server has of a journal.
type JournalState struct {
	First, Last uint64 // Last is 0 when there is nothing
	// Whole says that it has all that was ever acknowledged. Not so if the
	// machine went down since, as the end may not have been on the disk, or if
	// some of it can't be read.
	Whole bool
}

// JournalChange is one that was added to a journal.
type JournalChange struct {
	N    uint64
	Body []byte
}
