package meta

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// What the library doesn't do by itself.
func TestCodec(t *testing.T) {
	// The same value has the same bytes, whatever order a map gives.
	for _, n := range []int{0, 1, 15, 16, 40} {
		texts, lists := Texts{}, Lists{}
		for i := range n {
			k := strings.Repeat("k", i*9) + fmt.Sprint(i) // 1 to 353 bytes
			texts[k], lists[k] = strings.Repeat("v", 70_000*(i%2)), []string{"a", "", k}
			if i%5 == 0 {
				lists[k] = nil
			}
		}
		a := Encode(&Inode{Ino: 5, Meta: texts, Tags: texts})
		b := Encode(&Server{ID: "x", DiskTags: lists})
		for range 20 {
			if string(Encode(&Inode{Ino: 5, Meta: texts, Tags: texts})) != string(a) || string(Encode(&Server{ID: "x", DiskTags: lists})) != string(b) {
				t.Fatalf("%d in a map: other bytes for the same", n)
			}
		}
		if i := unpack[Inode](a); !reflect.DeepEqual(i.Meta, texts) || !reflect.DeepEqual(i.Tags, texts) || i.Ino != 5 {
			t.Errorf("%d in a map: read otherwise", n)
		}
		if s := unpack[Server](b); !reflect.DeepEqual(s.DiskTags, lists) || s.ID != "x" {
			t.Errorf("%d lists in a map: read otherwise", n)
		}
	}
	// Not there isn't the same as empty.
	for _, m := range []Texts{nil, {}} {
		var a Attrs
		if err := Decode(Encode(&Attrs{Meta: m}), &a); err != nil || (a.Meta == nil) != (m == nil) {
			t.Errorf("%#v is read as %#v, %v", m, a.Meta, err)
		}
	}
	// Nothing is read as nothing, over what was there.
	q := Query{Name: "x"}
	if err := Decode(Encode(nil), &q); err != nil || !reflect.DeepEqual(q, Query{}) {
		t.Errorf("%+v, %v", q, err)
	}
	// What was read stays as it is when its bytes are used again.
	b := Encode(&Command{Op: "op", Body: []byte("body")})
	var c Command
	if err := Decode(b, &c); err != nil {
		t.Fatal(err)
	}
	clear(b)
	if c.Op != "op" || string(c.Body) != "body" {
		t.Errorf("%q %q", c.Op, c.Body)
	}
	// Damaged is an error, and nothing worse.
	b = Encode(&Command{Op: "op", Body: []byte("body")})
	for i := range b {
		if Decode(b[:i], &c) == nil {
			t.Errorf("%d of %d bytes are enough", i, len(b))
		}
	}
}
