package meta

import (
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// Many inodes read together are the same as read one by one, in whichever order,
// and with some that aren't there.
func TestInodes(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := uint64(0)
	do := func(op string, body, into any) {
		t.Helper()
		n++
		res, err := s.Apply([]mlog.Entry{entry(n, op, body)})
		if err != nil {
			t.Fatal(err)
		}
		if r := res[0].(*Reply); r.Err != nil {
			t.Fatal(op, r.Err)
		} else if into != nil {
			if err := Decode(r.Body, into); err != nil {
				t.Fatal(err)
			}
		}
	}
	var b Bucket
	do("init", &Init{ChunkSize: 1 << 20}, nil)
	do("bucket-create", &CreateBucket{Name: "files", Copies: 1}, &b)
	var all []uint64
	for k := range 300 {
		var i Inode
		name := string(rune('a'+k%26)) + string(rune('a'+k/26))
		do("make", &Make{Parent: b.Root, Name: name, Kind: []Kind{File, Dir}[k%7/6], Mode: 0644}, &i)
		if all = append(all, i.Ino); k%5 == 0 {
			do("remove", &Remove{Parent: b.Root, Name: name, Dir: i.Kind == Dir}, nil)
		}
	}
	first, last := all[0], all[len(all)-1]
	all = append(all, 0, 1, first-1, last+1, last+2, ^uint64(0), last, last, last-1, last)
	for range 5 {
		s.View(func(v *View) error {
			in := inodes{t: v.t}
			defer in.close()
			there := 0
			for _, ino := range all {
				want, ok := v.t.inode(ino)
				got, ok2 := in.get(ino)
				if ok != ok2 || !reflect.DeepEqual(want, got) {
					t.Errorf("%d: %v %v, and together %v %v", ino, want, ok, got, ok2)
				}
				if ok {
					there++
				}
			}
			if there < 200 {
				t.Error("only there: ", there)
			}
			return nil
		})
		rand.Shuffle(len(all), func(a, b int) { all[a], all[b] = all[b], all[a] })
	}
}
