package nfs

import (
	"bytes"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/willscott/go-nfs-client/nfs/xdr"
)

func TestXDRPut(t *testing.T) {
	for range 200 {
		a, b, s := rand.Uint32(), rand.Uint64(), strings.Repeat("ü", rand.IntN(6))+strings.Repeat("x", rand.IntN(5))
		at := FileTime{rand.Uint32(), a}
		mask := nfs4Bitmap{a, 7, 9}[:rand.IntN(4)]
		for _, v := range []any{a%2 == 0, a, FileType(a), nfs4Status(a), b, [2]uint32{a, a + 1}, s, []byte(s), []byte(nil), nfs4FSID{b, 3}, nfs4Time{-int64(b >> 1), a},
			nfs4DirEntry{a%2 == 0, b, s, nfs4FAttr{mask, []byte(s + "vals")}}, mask, nfs4DirListEnd{EOF: true}, int64(b),
			FileAttribute{FileType(a), 1, 2, a, 4, b, 6, [2]uint32{7, a}, 8, b, at, FileTime{1, 2}, FileTime{a, 3}}} {
			before := make([]byte, rand.IntN(70))
			want, got := bytes.NewBuffer(bytes.Clone(before)), bytes.NewBuffer(bytes.Clone(before))
			if err := xdr.Write(want, v); err != nil {
				t.Fatal(err)
			}
			if err := xdrPut(got, v); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want.Bytes(), got.Bytes()) {
				t.Fatalf("%T %+v:\n%x, not\n%x", v, v, got, want)
			}
		}
	}
}
