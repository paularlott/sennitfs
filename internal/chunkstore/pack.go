package chunkstore

import (
	"bytes"
	"encoding/binary"
	"sync"

	"github.com/klauspost/compress/s2"
)

// Chunks can be compressed, with S2. A chunk's name stays the hash of its
// content as it was, so the same content has the same name either way.

// packMin is the size from which on compressing is tried.
const packMin = 256

var packBufs = sync.Pool{New: func() any { return new([]byte) }}

// Pack compresses data. It returns nil when that saves less than a sixteenth,
// which S2 finds out quickly: it takes longer steps while it finds nothing.
//
// Each 16 KiB are compressed without looking at what is before, so that a part
// can be read without the rest: see part.go. Together they still are one block of
// S2, as such a block is its length and then one step after another.
func Pack(data []byte) []byte {
	if len(data) < packMin || len(data) > MaxSize {
		return nil
	}
	buf := packBufs.Get().(*[]byte)
	defer packBufs.Put(buf)
	if n := packedMost(len(data)); cap(*buf) < n {
		*buf = make([]byte, n)
	}
	b := packSegments((*buf)[:cap(*buf)], data)
	if len(b) > len(data)-len(data)/16 {
		return nil
	}
	return bytes.Clone(b)
}

// packedMost is how long what packSegments makes of n bytes can get. Each segment
// that can't be compressed takes a few bytes more, not only all of them together.
func packedMost(n int) int {
	return binary.MaxVarintLen64 + (n+segment-1)/segment*s2.MaxEncodedLen(segment)
}

// packSegments uses out if there is enough room in it.
func packSegments(out, data []byte) []byte {
	b := binary.AppendUvarint(out[:0], uint64(len(data)))
	for ; len(data) > 0; data = data[min(segment, len(data)):] {
		s := s2.Encode(b[len(b):cap(b)], data[:min(segment, len(data))]) // b, as it can be elsewhere than out by now
		_, n := binary.Uvarint(s)                                        // its own length isn't wanted
		b = append(b, s[n:]...)
	}
	return b
}

// Unpack is the reverse. The error is ErrCorrupt.
func Unpack(b []byte) ([]byte, error) {
	if n, err := s2.DecodedLen(b); err != nil || n > MaxSize {
		return nil, ErrCorrupt
	}
	data, err := s2.Decode(nil, b)
	if err != nil {
		return nil, ErrCorrupt
	}
	return data, nil
}

// UnpackedLen is how long what Unpack returns is.
func UnpackedLen(b []byte) (int, error) {
	n, err := s2.DecodedLen(b)
	if err != nil {
		return 0, ErrCorrupt
	}
	return n, nil
}

// is says whether b, packed or not, is the content that h names.
func (h Hash) is(b []byte, packed bool) bool { return h.isAnd(b, packed, func([]byte) {}) }

// isAnd calls and with the content if it is, which isn't there any more after that.
func (h Hash) isAnd(b []byte, packed bool, and func(data []byte)) bool {
	if !packed {
		if Sum(b) != h {
			return false
		}
		and(b)
		return true
	}
	n, err := s2.DecodedLen(b)
	if err != nil || n > MaxSize {
		return false
	}
	buf := packBufs.Get().(*[]byte) // it is only looked at
	defer packBufs.Put(buf)
	if cap(*buf) < n {
		*buf = make([]byte, n)
	}
	data, err := s2.Decode((*buf)[:n], b)
	if err != nil || Sum(data) != h {
		return false
	}
	and(data)
	return true
}

// content returns what a stored chunk is.
func content(b []byte, packed bool) ([]byte, error) {
	if packed {
		return Unpack(b)
	}
	return b, nil
}
