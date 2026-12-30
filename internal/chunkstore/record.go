package chunkstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
)

// Packs are files that chunks are added to the end of. Each record says all
// there is to know about it, so the index can be made again from the packs.
//
//	magic 4, kind 1, 0 1, stamps 2, size 4, pack 4, hash 32, stored at 8,
//	checksum of the data 4, checksum of the rest 4, then the stamps, then data
const (
	headSize  = 64
	stampSize = 24 // with when it was stored

	kindData   = 'D' // a chunk, with all stamps it has
	kindPacked = 'Z' // the same, compressed. size is what it takes
	kindStamp  = 'S' // one more stamp for a chunk stored before
	kindDelete = 'X' // a stamp is gone. size is the pack the chunk was in
)

var (
	magic = []byte("SNCK")
	table = crc32.MakeTable(crc32.Castagnoli)
)

type stamped struct {
	stamp Stamp
	at    int64
	pack  uint32 // of the record that has it. Not in the record itself.
}

type record struct {
	kind   byte
	hash   Hash
	size   uint32
	stamps []stamped
	data   []byte
}

// hasData says whether a record is a chunk, rather than something about one.
func (r *record) hasData() bool { return r.kind == kindData || r.kind == kindPacked }

func (r *record) length() int64 {
	n := int64(headSize + len(r.stamps)*stampSize)
	if r.hasData() {
		n += int64(r.size)
	}
	return n
}

// appendHead adds everything but the data to b.
func (r *record) appendHead(b []byte, pack uint32) []byte {
	start := len(b)
	b = append(b, magic...)
	b = append(b, r.kind, 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(r.stamps)))
	b = binary.BigEndian.AppendUint32(b, r.size)
	b = binary.BigEndian.AppendUint32(b, pack)
	b = append(b, r.hash[:]...)
	b = binary.BigEndian.AppendUint64(b, 0)
	b = binary.BigEndian.AppendUint32(b, crc32.Checksum(r.data, table))
	b = binary.BigEndian.AppendUint32(b, 0)
	for _, s := range r.stamps {
		b = append(b, s.stamp[:]...)
		b = binary.BigEndian.AppendUint64(b, uint64(s.at))
	}
	binary.BigEndian.PutUint32(b[start+headSize-4:], headSum(b[start:]))
	return b
}

func headSum(b []byte) uint32 {
	return crc32.Update(crc32.Checksum(b[:headSize-4], table), table, b[headSize:])
}

var errRecord = errors.New("not a record")

// scan calls fn with each record of a pack from an offset on. It skips what it
// can't read, and returns where the last good record ends and how many bytes it
// skipped before that.
func scan(f *os.File, pack uint32, from int64, fn func(at int64, r *record) error) (end, skipped int64, err error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	at := from
	for end = from; at < fi.Size(); {
		in := newReader(f, at, fi.Size())
		for {
			r, err := in.next(pack)
			if err == errRecord {
				break
			}
			if err != nil {
				return end, skipped, err
			}
			skipped += at - end
			if err := fn(at, r); err != nil {
				return end, skipped, err
			}
			at += r.length()
			end = at
		}
		if at >= fi.Size() {
			break
		}
		if at, err = find(f, at+1, fi.Size()); err != nil {
			return end, skipped, err
		}
	}
	return end, skipped, nil
}

// find returns the next place that looks like a record.
func find(f *os.File, at, size int64) (int64, error) {
	b := make([]byte, 1<<20)
	for at < size {
		n, err := f.ReadAt(b, at)
		if err != nil && err != io.EOF {
			return 0, err
		}
		if i := bytes.Index(b[:n], magic); i >= 0 {
			return at + int64(i), nil
		}
		if n < len(b) {
			break
		}
		at += int64(n - len(magic) + 1)
	}
	return size, nil
}

type reader struct {
	f          *os.File
	at, size   int64 // of what is after buf
	buf        []byte
	start, end int
}

func newReader(f *os.File, at, size int64) *reader {
	return &reader{f: f, at: at, size: size, buf: make([]byte, 1<<20)}
}

// peek returns the next n bytes, without going past them.
func (r *reader) peek(n int) ([]byte, error) {
	if r.end-r.start < n {
		if n > len(r.buf) {
			b := make([]byte, n+1<<20)
			copy(b, r.buf[r.start:r.end])
			r.buf, r.end = b, r.end-r.start
		} else {
			r.end = copy(r.buf, r.buf[r.start:r.end])
		}
		r.start = 0
		want := min(int64(len(r.buf)-r.end), r.size-r.at)
		if int64(r.end)+want < int64(n) {
			return nil, errRecord
		}
		if _, err := r.f.ReadAt(r.buf[r.end:r.end+int(want)], r.at); err != nil {
			return nil, err
		}
		r.at += want
		r.end += int(want)
	}
	return r.buf[r.start : r.start+n], nil
}

// next returns the record here. Its data is only good until the next call.
func (r *reader) next(pack uint32) (*record, error) {
	b, err := r.peek(headSize)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(b[:4], magic) || binary.BigEndian.Uint32(b[12:]) != pack {
		return nil, errRecord
	}
	rec := &record{kind: b[4], size: binary.BigEndian.Uint32(b[8:])}
	stamps := int(binary.BigEndian.Uint16(b[6:]))
	n := headSize + stamps*stampSize
	if rec.hasData() {
		if rec.size > MaxSize {
			return nil, errRecord
		}
		n += int(rec.size)
	}
	if b, err = r.peek(n); err != nil {
		return nil, err
	}
	head := b[:headSize+stamps*stampSize]
	if headSum(head) != binary.BigEndian.Uint32(b[headSize-4:]) {
		return nil, errRecord
	}
	if rec.data = b[len(head):]; crc32.Checksum(rec.data, table) != binary.BigEndian.Uint32(b[headSize-8:]) {
		return nil, errRecord
	}
	copy(rec.hash[:], b[16:])
	for s := head[headSize:]; len(s) > 0; s = s[stampSize:] {
		x := stamped{at: int64(binary.BigEndian.Uint64(s[16:]))}
		copy(x.stamp[:], s)
		rec.stamps = append(rec.stamps, x)
	}
	r.start += n
	return rec, nil
}
