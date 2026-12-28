package chunkstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"

	"github.com/dgraph-io/badger/v4"
	"golang.org/x/sys/unix"
)

// Badger treats a damaged entry in a value log file as the end of the file.
// When opening it then cuts off the rest, and when collecting garbage it
// deletes the rest, so one bad byte could lose a whole file of good chunks.
//
// reseal prevents that. It gives a damaged entry that is followed by good ones
// a checksum that matches, so that Badger goes on past it. The chunk is no less
// damaged: its hash doesn't match, and that is what the store checks.
//
// The format (badger v4.9, value.go and structs.go): 20 bytes, then for each
// entry meta, user meta, varints for key length, value length and expiry, the
// key, the value, and the CRC-32C of it all, big-endian. The only entries here
// are content, with a key of 'd', the hash, and Badger's 8-byte version.

const (
	vlogHeader  = 20
	vlogKeyLen  = dataKeyLen + 8
	vlogMinSize = 2 + 1 + 2 + 1 + vlogKeyLen + valueThreshold + crc32.Size
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// It returns the hashes of the chunks in the file.
func (d *badgerData) reseal(path string) (hashes []Hash, err error) {
	err = d.mapped(path, func(b []byte) (changed bool) {
		n := resealEntries(b)
		if n > 0 {
			d.s.log.Error("found damaged chunks in the value log", "file", path, "places", n)
		}
		entries(b, func(e []byte) {
			if h, _, ok := entryContent(e); ok {
				hashes = append(hashes, h)
			}
		})
		return n > 0
	})
	return hashes, err
}

// salvage looks through the value log for good copies of content whose current
// one is damaged.
func (d *badgerData) salvage(want map[Hash]bool, found func(Hash)) error {
	files, err := valueLogFiles(d.dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		var ferr error
		err := d.mapped(f, func(b []byte) bool {
			entries(b, func(e []byte) {
				h, data, ok := entryContent(e)
				if !ok || !want[h] || ferr != nil || Sum(data) != h {
					return
				}
				ferr = d.s.db.Update(func(txn *badger.Txn) error { return d.write(txn, h, bytes.Clone(data)) })
				if ferr == nil {
					delete(want, h)
					found(h)
				}
			})
			return false
		})
		if err := errors.Join(err, ferr); err != nil {
			return err
		}
	}
	return nil
}

// mapped calls fn with a file in memory, and syncs it if fn changed it.
func (d *badgerData) mapped(path string, fn func(b []byte) (changed bool)) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() <= vlogHeader {
		return nil
	}
	b, err := unix.Mmap(int(f.Fd()), 0, int(fi.Size()), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("mapping %s: %w", path, err)
	}
	defer unix.Munmap(b)
	defer d.s.catchFault(&err)()
	if fn(b) {
		if err := unix.Msync(b, unix.MS_SYNC); err != nil {
			return err
		}
		return f.Sync()
	}
	return nil
}

// entries calls fn with each entry up to the first bad one.
func entries(b []byte, fn func(e []byte)) {
	for pos := vlogHeader; pos < len(b); {
		n, _ := vlogLength(b[pos:])
		if n == 0 {
			return
		}
		fn(b[pos : pos+n])
		pos += n
	}
}

// entryContent takes an entry apart. ok is false for one that covers a gap.
func entryContent(e []byte) (h Hash, data []byte, ok bool) {
	_, k := binary.Uvarint(e[3:8])
	key := e[3+k+1:]
	return keyHash(key[:dataKeyLen]), key[vlogKeyLen : len(key)-crc32.Size], key[0] == dataPrefix
}

func resealEntries(b []byte) (fixed int) {
	var damaged [][2]int // entries whose length is believable, but not their checksum
	for pos := vlogHeader; pos < len(b); {
		n, ok := vlogEntry(b[pos:])
		if n > 0 && !ok {
			damaged = append(damaged, [2]int{pos, pos + n})
			pos += n
			continue
		}
		if ok {
			for _, e := range damaged {
				// Badger also stops at flags it doesn't expect. These have none.
				b[e[0]], b[e[0]+1] = 0, 0
				sealEntry(b[e[0]:e[1]])
				fixed++
			}
			damaged = damaged[:0]
			pos += n
			continue
		}
		// Not an entry at all. Unless there is a good one further on, this is the
		// end. The lengths of the damaged ones before it may be wrong as well.
		start := pos
		if len(damaged) > 0 {
			start = damaged[0][0]
			damaged = damaged[:0]
		}
		next := nextEntry(b, start+1)
		if next < 0 {
			break
		}
		if !coverGap(b[start:next]) {
			break
		}
		fixed++
		pos = next
	}
	return fixed
}

// vlogEntry returns the length of the entry at the start of b, 0 if there
// can't be one, and whether its checksum is right.
func vlogEntry(b []byte) (n int, ok bool) {
	n, ok = vlogLength(b)
	return n, ok && crc32.Checksum(b[:n-crc32.Size], castagnoli) == binary.BigEndian.Uint32(b[n-crc32.Size:])
}

func vlogLength(b []byte) (n int, ok bool) {
	if len(b) < vlogMinSize {
		return 0, false
	}
	// The key's length is one byte, the value's two to four, the expiry 0.
	if int(b[2]) != vlogKeyLen {
		return 0, false
	}
	size, k := binary.Uvarint(b[3:8])
	if k <= 0 || size < valueThreshold || size > MaxSize || b[3+k] != 0 {
		return 0, false
	}
	n = 3 + k + 1 + vlogKeyLen + int(size) + crc32.Size
	if b[3+k+1] != dataPrefix && b[3+k+1] != coverPrefix || n > len(b) {
		return 0, false
	}
	return n, true
}

func sealEntry(e []byte) {
	end := len(e) - crc32.Size
	binary.BigEndian.PutUint32(e[end:], crc32.Checksum(e[:end], castagnoli))
}

// nextEntry finds the first good entry from pos on, or -1.
func nextEntry(b []byte, pos int) int {
	for pos+2 < len(b) {
		i := bytes.IndexByte(b[pos+2:], byte(vlogKeyLen))
		if i < 0 {
			break
		}
		pos += i
		if _, ok := vlogEntry(b[pos:]); ok {
			return pos
		}
		pos++
	}
	return -1
}

// coverPrefix starts the key of an entry that covers a gap. No such key is in
// the database, so Badger takes the entry for garbage.
const coverPrefix = 'x'

// coverGap turns the whole of gap into entries that Badger skips.
func coverGap(gap []byte) bool {
	for len(gap) > 0 {
		if len(gap) < vlogMinSize {
			return false
		}
		n := len(gap)
		if n > MaxSize {
			n = min(MaxSize, n-vlogMinSize)
		}
		e := gap[:n]
		fixedPart := 3 + 1 + vlogKeyLen + crc32.Size
		k := 0
		for try := 2; try <= 4; try++ { // a varint longer than needed is still valid
			if n-fixedPart-try < 1<<(7*try) {
				k = try
				break
			}
		}
		e[0], e[1], e[2] = 0, 0, byte(vlogKeyLen)
		v := uint64(n - fixedPart - k)
		for i := range k {
			c := byte(v>>(7*i)) & 0x7f
			if i < k-1 {
				c |= 0x80
			}
			e[3+i] = c
		}
		e[3+k] = 0
		clear(e[4+k : 4+k+vlogKeyLen])
		e[4+k] = coverPrefix
		sealEntry(e)
		gap = gap[n:]
	}
	return true
}
