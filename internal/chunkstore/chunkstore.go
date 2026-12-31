// Package chunkstore keeps chunks, named by the SHA-256 of their content, in
// one directory of one disk.
//
// Every stored copy has a stamp, a random number. Storing the same content
// again adds a stamp but not the data again, and the data goes when its last
// stamp is deleted. So an order to delete an old copy can't remove one made
// since.
//
// Chunks are added to the end of large files, packs, by one writer for all
// requests waiting at the time. An index says where each is. It can be made
// again from the packs, and only they are ever flushed. The space of deleted
// chunks comes back by copying what is left of a pack to the current one.
package chunkstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
)

// CopiesDir is a folder for files that aren't chunks but count towards a limit.
const CopiesDir = "masters"

// MaxSize is the largest chunk that can be stored.
const MaxSize = 4 << 20

var (
	ErrNotFound = errors.New("chunkstore: chunk not found")
	ErrCorrupt  = errors.New("chunkstore: stored chunk is damaged")
	ErrMismatch = errors.New("chunkstore: data doesn't match its hash")
	ErrTooLarge = errors.New("chunkstore: chunk is too large")
	ErrFull     = errors.New("chunkstore: disk is full")
	ErrStuck    = errors.New("chunkstore: the disk doesn't answer")
	ErrLocked   = errors.New("chunkstore: directory is in use by another process")
	ErrClosed   = errors.New("chunkstore: store is closed")
)

// Hash is the SHA-256 of a chunk's content, which is also its name.
type Hash [sha256.Size]byte

func (h Hash) String() string { return hex.EncodeToString(h[:]) }

// Sum returns the hash of data.
func Sum(data []byte) Hash { return sha256.Sum256(data) }

// ParseHash reads what Hash.String wrote.
func ParseHash(s string) (h Hash, err error) {
	return h, parseHex(h[:], s, "hash")
}

// Stamp is the random id of one stored copy.
type Stamp [16]byte

func (s Stamp) String() string { return hex.EncodeToString(s[:]) }

// ParseStamp reads what Stamp.String wrote.
func ParseStamp(s string) (st Stamp, err error) {
	return st, parseHex(st[:], s, "stamp")
}

func newStamp() (s Stamp) {
	rand.Read(s[:]) // never fails: it ends the program instead
	return s
}

func parseHex(dst []byte, s, what string) error {
	if len(s) != hex.EncodedLen(len(dst)) {
		return fmt.Errorf("chunkstore: %s has %d characters, not %d", what, len(s), hex.EncodedLen(len(dst)))
	}
	if _, err := hex.Decode(dst, []byte(s)); err != nil {
		return fmt.Errorf("chunkstore: bad %s: %w", what, err)
	}
	return nil
}

// Info describes one stamp.
type Info struct {
	Hash     Hash
	Stamp    Stamp
	Size     uint32 // as stored
	StoredAt int64  // Unix milliseconds
}

// Usage is how full a disk is.
type Usage struct {
	Total, Free uint64 // of the filesystem without Options.MinFree, or of Options.Limit if that is less
	Used        uint64 // bytes of live chunk data as stored, each chunk counted once
	Chunks      int64  // different chunks, however many stamps they have
	// Reads and Writes are how often packs were read and written since Open. What
	// the kernel had in memory counts too, and the index doesn't.
	Reads, Writes uint64
}

// Options for Open.
type Options struct {
	// FlushEvery is how often what was written is flushed to the disk, 0 for
	// before Put and Delete return. A power cut can take what was stored since.
	// It is missed when the store is opened again.
	FlushEvery time.Duration
	Logger     *slog.Logger

	// MinFree is the space to leave free: Put returns ErrFull rather than go
	// below it. Deleting, compacting and the index need some of it. 0 means 2% of
	// the filesystem, but not more than 1 GiB, and on a small one not less than
	// 256 MiB or a tenth.
	MinFree uint64
	// Limit is the most space to take of the filesystem, with all that is needed
	// besides chunks, 0 for no limit. Put returns ErrFull a little below it, so
	// that there is room for compacting. What is there already stays.
	Limit uint64
	// Others is how many bytes there are of what isn't the store's but counts
	// towards the limit too, nil for none. It isn't called before Open returns.
	Others func() int64
	// SumsBytes is how much memory to use for the checksums of blocks, for reading
	// parts of chunks (64 MiB). That is about 1.3 KB for a chunk of 1 MiB.
	SumsBytes int64
	// CacheBytes is how much memory to use for what is read of the index, which
	// says where each chunk is (128 MiB).
	CacheBytes int64
	// PackSize is about how large each pack gets: 512 MiB, or what there is always
	// room for to compact one, on a small disk.
	PackSize int64
	// Slow is how long a write may take before the disk is Stuck (10 s).
	Slow time.Duration

	files vfs.FS // of the index, for tests
	write func() // called before each write, for tests
}

// Store keeps chunks on one disk. All methods can be used concurrently.
type Store interface {
	// ID is a UUID written in the directory when it was first opened.
	ID() string
	// Put stores data, which must hash to h, and returns a new stamp for it.
	Put(h Hash, data []byte) (Stamp, error)
	// PutPacked is Put for what Pack made of the data. It is stored like that.
	PutPacked(h Hash, b []byte) (Stamp, error)
	// Get returns a chunk after checking it against h. It returns ErrNotFound,
	// or ErrCorrupt if the chunk is there but can't be read back intact.
	Get(h Hash) ([]byte, error)
	// GetPacked is Get, but returns what was stored: if packed, Unpack makes the
	// content of it. There is room for one more byte behind it.
	GetPacked(h Hash) (b []byte, packed bool, err error)
	// GetPart returns the blocks that n bytes from off on are in, checked as Get
	// does. What is beyond the end is left out.
	GetPart(h Hash, off, n int) (*Part, error)
	// Has reports whether the copy with that stamp is there. It doesn't read
	// the content.
	Has(h Hash, s Stamp) (bool, error)
	// Delete removes a stamp, and the content with the last one. Removing a
	// stamp that isn't there is not an error.
	Delete(h Hash, s Stamp) error
	// List returns stamps in hash order, starting strictly after a hash. It
	// returns about max, and more rather than split one hash's stamps. An empty
	// result means the end.
	List(after Hash, max int) ([]Info, error)
	Usage() (Usage, error)
	// Room returns ErrFull if there is none for another n bytes.
	Room(n int) error
	// Stuck says that the disk hasn't come to an end with a write for long. Put
	// returns ErrStuck then, and the chunk may still get there.
	Stuck() bool
	// Sync returns once all that was stored before is on the disk.
	Sync() error
	// Reclaim compacts the packs it is worth it for. Other calls can go on
	// meanwhile.
	Reclaim(ctx context.Context) error
	Close() error
}
