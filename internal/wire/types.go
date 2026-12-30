package wire

import (
	"time"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
)

type (
	// Hello is what a chunk server tells the active master every few seconds.
	// /master/hello -> Welcome
	Hello struct {
		Server   meta.Server
		Instance string // another one each time the process starts
		Disks    []meta.DiskStatus
		// Second is where other chunk servers can reach it on a network of
		// their own, if there is one.
		Second  string
		Traffic meta.Traffic
		// Read are chunks read since the last time that may have been idle: see
		// Welcome.Watch.
		Read    []meta.Hash
		KeysSum []byte // of the keys it knows, see meta.Keys
	}
	Welcome struct {
		Epoch uint64
		// Draining are the disks of the server that are to get no new chunks.
		Draining []string
		// Keep is for how long to remember when chunks were last read, 0 for not
		// at all, and Watch the disks of which reads are told at once.
		Keep  time.Duration
		Watch []string
		// Keys are the ids of all that are good, if the server has others.
		Keys *GoodKeys
		// ReceiptKey is for its receipts, and Now the log's time: see meta.Receipt.
		ReceiptKey []byte
		Now        int64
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
		// Read is when each was last read by a client, in Unix seconds and at
		// times a little later, 0 for not known. It is noted since Since, 0 for
		// not at all.
		Read  []int64
		Since int64
	}

	// Verify reads copies and says what is wrong. /chunks/verify -> Verified
	Verify struct {
		Items []Item
		// Look only sees whether the copy is listed, without reading it.
		Look bool
		// Sync first makes all that is stored on the disks of these durable. The
		// answer has Synced if that was done.
		Sync bool
	}
	Item struct {
		Hash meta.Hash
		Copy meta.Copy
	}
	Verified struct {
		States []CopyState
		Synced bool
	}

	// DeleteChunks deletes condemned copies. /chunks/delete -> Verified, with
	// Missing for those that are gone.
	DeleteChunks struct {
		Epoch uint64
		Items []Item
	}
	// Pull has a chunk server fetch a chunk from another. /chunks/pull -> meta.Copy
	Pull struct {
		Epoch uint64
		Hash  meta.Hash
		From  []meta.Address
		Soon  bool // it was just written: don't let everything else go first
		// Second has addresses to try before those in From, by server.
		Second map[string]string
		// Disk to store it on, "" for any.
		Disk string
		// Data is the chunk, if the masters have it: then it isn't fetched.
		Data []byte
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
