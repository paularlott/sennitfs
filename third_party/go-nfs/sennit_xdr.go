package nfs

import (
	"bytes"
	"encoding/binary"

	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// xdrPut is xdr.Write for a buffer. It writes what a listing has for each of its
// files without looking at how the type is made, which took most of the time.
func xdrPut(b *bytes.Buffer, v any) error {
	to := b.AvailableBuffer()
	u32, u64 := binary.BigEndian.AppendUint32, binary.BigEndian.AppendUint64
	switch v := v.(type) {
	case bool:
		to = appendBool(to, v)
	case uint32:
		to = u32(to, v)
	case FileType:
		to = u32(to, uint32(v))
	case nfs4Status:
		to = u32(to, uint32(v))
	case uint64:
		to = u64(to, v)
	case [2]uint32:
		to = u32(u32(to, v[0]), v[1])
	case string:
		to = appendOpaque(to, v)
	case []byte:
		to = appendOpaque(to, v)
	case nfs4FSID:
		to = u64(u64(to, v.Major), v.Minor)
	case nfs4Time:
		to = u32(u64(to, uint64(v.Seconds)), v.Nseconds)
	case nfs4DirEntry:
		to = appendOpaque(u64(appendBool(to, v.Follows), v.Cookie), v.Name)
		to = u32(to, uint32(len(v.Attrs.Mask)))
		for _, x := range v.Attrs.Mask {
			to = u32(to, x)
		}
		to = appendOpaque(to, v.Attrs.Vals)
	case FileAttribute:
		for _, x := range []uint32{uint32(v.Type), v.FileMode, v.Nlink, v.UID, v.GID} {
			to = u32(to, x)
		}
		to = u32(u32(u64(u64(to, v.Filesize), v.Used), v.SpecData[0]), v.SpecData[1])
		to = u64(u64(to, v.FSID), v.Fileid)
		for _, x := range []FileTime{v.Atime, v.Mtime, v.Ctime} {
			to = u32(u32(to, x.Seconds), x.Nseconds)
		}
	default:
		return xdr.Write(b, v)
	}
	b.Write(to)
	return nil
}

func appendBool(to []byte, v bool) []byte {
	if v {
		return append(to, 0, 0, 0, 1)
	}
	return append(to, 0, 0, 0, 0)
}

// appendOpaque appends the length, the bytes, and zeros up to a multiple of four.
func appendOpaque[T string | []byte](to []byte, v T) []byte {
	to = append(binary.BigEndian.AppendUint32(to, uint32(len(v))), v...)
	return append(to, "\x00\x00\x00"[:-len(v)&3]...)
}
