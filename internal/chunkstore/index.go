package chunkstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/vfs"
)

// The index is in Pebble without a log of its own: after a crash it is as it
// was some time before, and the records since are read again. Its keys are
//
//	"c" hash   where a chunk is, and its stamps
//	"p" pack   how much of a pack is in use
//	"at"       all records before this place are in the index and on the disk,
//	           and all before this one are in the index

// entry is what the index has on a chunk.
type entry struct {
	pack   uint32 // 0 when its content was lost
	at     uint32 // of the data
	size   uint32 // of what is stored
	packed bool   // that is compressed
	stamps []stamped
}

// packedBit is set in the size of what is compressed. No chunk is that large.
const packedBit = 1 << 31

func (e *entry) has(s Stamp) bool {
	for _, x := range e.stamps {
		if x.stamp == s {
			return true
		}
	}
	return false
}

func chunkKey(h Hash) []byte { return append([]byte("c"), h[:]...) }
func packKey(id uint32) []byte {
	return binary.BigEndian.AppendUint32([]byte("p"), id)
}

var keyAt = []byte("at")

func (e *entry) encode() []byte {
	b := make([]byte, 0, 12+len(e.stamps)*(stampSize+4))
	b = binary.BigEndian.AppendUint32(b, e.pack)
	b = binary.BigEndian.AppendUint32(b, e.at)
	size := e.size
	if e.packed {
		size |= packedBit
	}
	b = binary.BigEndian.AppendUint32(b, size)
	for _, s := range e.stamps {
		b = append(b, s.stamp[:]...)
		b = binary.BigEndian.AppendUint64(b, uint64(s.at))
		b = binary.BigEndian.AppendUint32(b, s.pack)
	}
	return b
}

func decodeEntry(b []byte) (*entry, error) {
	if len(b) < 12 || (len(b)-12)%(stampSize+4) != 0 {
		return nil, errors.New("chunkstore: damaged index")
	}
	e := &entry{pack: binary.BigEndian.Uint32(b), at: binary.BigEndian.Uint32(b[4:]), size: binary.BigEndian.Uint32(b[8:]),
		stamps: make([]stamped, 0, (len(b)-12)/(stampSize+4))}
	e.packed, e.size = e.size&packedBit != 0, e.size&^packedBit
	for b = b[12:]; len(b) > 0; b = b[stampSize+4:] {
		x := stamped{at: int64(binary.BigEndian.Uint64(b[16:])), pack: binary.BigEndian.Uint32(b[24:])}
		copy(x.stamp[:], b)
		e.stamps = append(e.stamps, x)
	}
	return e, nil
}

// indexCache is the default of Options.CacheBytes.
const indexCache = 128 << 20

func openIndex(dir string, cache int64, files vfs.FS, log *slog.Logger) (*pebble.DB, error) {
	o := &pebble.Options{
		FS: files, DisableWAL: true, FormatMajorVersion: pebble.FormatNewest, Logger: pebbleLog{log},
		CacheSize: cache, MemTableSize: 32 << 20, MemTableStopWritesThreshold: 4,
		L0CompactionThreshold: 4, LBaseMaxBytes: 128 << 20, BytesPerSync: 1 << 20,
		CompactionConcurrencyRange: func() (int, int) { return 1, 2 },
	}
	for i := range o.Levels {
		o.Levels[i].FilterPolicy = bloom.FilterPolicy(10)
		o.Levels[i].FilterType = pebble.TableFilter
	}
	o.Levels[0].BlockSize = 8 << 10
	return pebble.Open(dir, o)
}

// packsFirst has the packs flushed before any of the index is written to the disk.
// Else after a power cut it could say that chunks are there which never got there,
// and no longer where one was that was being moved. The index writes out what it
// has in memory once that is some 32 MB, so there are few more flushes by this.
type packsFirst struct {
	vfs.FS
	s *store
}

// fromMemory is what Pebble calls the files it writes from memory. The others are
// made of those.
const fromMemory = "pebble-memtable-flush"

func (f packsFirst) Create(name string, c vfs.DiskWriteCategory) (vfs.File, error) {
	if c == fromMemory {
		// If that fails nothing more is stored. Pebble would try again for ever.
		if err := f.s.flushNow(); err != nil {
			f.s.breaks(err)
		}
	}
	return f.FS.Create(name, c)
}

func (f packsFirst) Unwrap() vfs.FS { return f.FS }

type pebbleLog struct{ l *slog.Logger }

func (pebbleLog) Infof(string, ...any) {}
func (p pebbleLog) Errorf(f string, a ...any) {
	p.l.Error("pebble: " + strings.TrimSpace(fmt.Sprintf(f, a...)))
}
func (p pebbleLog) Fatalf(f string, a ...any) {
	p.Errorf(f, a...)
	panic("pebble: " + fmt.Sprintf(f, a...))
}

func (s *store) lookup(r pebble.Reader, h Hash) (*entry, error) {
	v, c, err := r.Get(chunkKey(h))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return decodeEntry(v)
}

// entries goes through the index in hash order.
func entries(r pebble.Reader, from []byte, fn func(h Hash, e *entry) (more bool, err error)) error {
	it, err := r.NewIter(&pebble.IterOptions{LowerBound: from, UpperBound: []byte("d")})
	if err != nil {
		return err
	}
	for ok := it.First(); ok; ok = it.Next() {
		v, err := it.ValueAndErr()
		if err != nil {
			return errors.Join(err, it.Close())
		}
		e, err := decodeEntry(v)
		if err != nil {
			return errors.Join(err, it.Close())
		}
		var h Hash
		copy(h[:], it.Key()[1:])
		if more, err := fn(h, e); err != nil || !more {
			return errors.Join(err, it.Close())
		}
	}
	return it.Close()
}
