package chunkstore

import (
	"bytes"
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
func Pack(data []byte) []byte {
	if len(data) < packMin || len(data) > MaxSize {
		return nil
	}
	buf := packBufs.Get().(*[]byte)
	defer packBufs.Put(buf)
	if n := s2.MaxEncodedLen(len(data)); cap(*buf) < n {
		*buf = make([]byte, n)
	}
	b := s2.Encode((*buf)[:cap(*buf)], data)
	if len(b) > len(data)-len(data)/16 {
		return nil
	}
	return bytes.Clone(b)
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

// content returns what a stored chunk is.
func content(b []byte, packed bool) ([]byte, error) {
	if packed {
		return Unpack(b)
	}
	return b, nil
}
