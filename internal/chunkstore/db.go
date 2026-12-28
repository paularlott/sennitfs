package chunkstore

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/dgraph-io/badger/v4"
	"github.com/dgraph-io/badger/v4/options"
)

// Keys. Stamps and content are apart so that going through the stamps doesn't
// go near the content.
//
//	's' hash stamp -> size (4 bytes), time stored (8 bytes)
//	'd' hash       -> content (kind badger only)
//	'z'            -> nothing, see badgerData.reclaim
const (
	stampPrefix = 's'
	dataPrefix  = 'd'
	flushKey    = 'z'

	hashLen     = len(Hash{})
	stampLen    = len(Stamp{})
	stampKeyLen = 1 + hashLen + stampLen
	dataKeyLen  = 1 + hashLen
)

// Values from this size go to the value log. Smaller ones stay in the tree, as
// the pointer and the bookkeeping would take about as much.
const valueThreshold = 256

func stampKey(h Hash, s Stamp) []byte {
	k := make([]byte, 0, stampKeyLen)
	k = append(k, stampPrefix)
	k = append(k, h[:]...)
	return append(k, s[:]...)
}

func hashKey(prefix byte, h Hash) []byte {
	return append([]byte{prefix}, h[:]...)
}

func keyHash(k []byte) (h Hash) {
	copy(h[:], k[1:])
	return h
}

func encodeInfo(size uint32, storedAt int64) []byte {
	v := binary.BigEndian.AppendUint32(nil, size)
	return binary.BigEndian.AppendUint64(v, uint64(storedAt))
}

func decodeInfo(item *badger.Item) (in Info, err error) {
	k := item.Key()
	if len(k) != stampKeyLen {
		return in, fmt.Errorf("chunkstore: stamp key of %d bytes", len(k))
	}
	in.Hash = keyHash(k)
	copy(in.Stamp[:], k[dataKeyLen:])
	err = item.Value(func(v []byte) error {
		if len(v) != 12 {
			return fmt.Errorf("chunkstore: stamp record of %d bytes", len(v))
		}
		in.Size = binary.BigEndian.Uint32(v)
		in.StoredAt = int64(binary.BigEndian.Uint64(v[4:]))
		return nil
	})
	return in, err
}

// openDB opens Badger for many small keys and, in the kind badger, content of
// about 1 MiB. The tree is small, some 200 bytes for each chunk, so the
// defaults, meant for databases that live in it, are cut down: about 30 MB of
// memory for each disk.
func openDB(dir string, valueLogFileSize int64, sync bool, log *badgerLog) (*badger.DB, error) {
	if err := RemoveEmpty(dir); err != nil {
		return nil, err
	}
	db, err := badger.Open(badger.DefaultOptions(dir).
		WithLogger(log).
		WithSyncWrites(sync).
		WithMetricsEnabled(false).
		WithDetectConflicts(false). // the store's locks do that
		WithNumVersionsToKeep(1).
		WithValueThreshold(valueThreshold).
		WithValueLogFileSize(valueLogFileSize).
		// The store checks the hash anyway, but without this Badger trusts a damaged
		// length, and then never lets go of a lock (value.go, Read).
		WithVerifyValueChecksum(true).
		WithCompression(options.None). // hashes and stamps don't compress
		WithBlockCacheSize(0).         // without compression the page cache does it
		WithIndexCacheSize(0).
		WithMemTableSize(8 << 20).
		WithNumMemtables(2).
		WithNumCompactors(2).
		WithChecksumVerificationMode(options.OnTableRead))
	if err != nil {
		return nil, err // Badger returns a database as well, already closed
	}
	return db, nil
}

// RemoveEmpty removes empty log files. Badger creates and removes them in two
// steps, and if the process is killed in between it finds an empty file and
// never opens again ("Create a new file").
func RemoveEmpty(dir string) error {
	for _, pattern := range []string{"*.vlog", "*.mem"} {
		files, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return err
		}
		for _, f := range files {
			fi, err := os.Stat(f)
			if err == nil && fi.Size() == 0 {
				err = os.Remove(f)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// badgerLog passes Badger's messages on, and notices the one failure it logs
// but doesn't return.
type badgerLog struct {
	*slog.Logger
	syncFailed atomic.Bool
}

func (l *badgerLog) Errorf(f string, a ...any) {
	// Badger ignores a failed fsync of the value log (value.go, write), and
	// would acknowledge the write.
	if strings.Contains(f, "curlf sync") {
		l.syncFailed.Store(true)
	}
	l.Error("badger: " + strings.TrimSpace(fmt.Sprintf(f, a...)))
}

func (l *badgerLog) Warningf(f string, a ...any) {
	l.Warn("badger: " + strings.TrimSpace(fmt.Sprintf(f, a...)))
}

// Badger's Info is about its own workings.
func (l *badgerLog) Infof(f string, a ...any)  { l.Debugf(f, a...) }
func (l *badgerLog) Debugf(f string, a ...any) {}
