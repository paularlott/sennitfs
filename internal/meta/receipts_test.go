package meta

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"
)

// Every kind of command that has receipts is among those whose receipts are
// looked at, which finds them by their short name.
func TestReceiptsAreChecked(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "commands.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ast.Inspect(f, func(x ast.Node) bool {
		y, ok := x.(*ast.TypeSpec)
		if !ok {
			return true
		}
		s, ok := y.Type.(*ast.StructType)
		if !ok {
			return true
		}
		for _, f := range s.Fields.List {
			a, ok := f.Type.(*ast.ArrayType)
			if !ok {
				continue
			}
			if of, ok := a.Elt.(*ast.Ident); !ok || of.Name != "Receipt" || f.Names[0].Name != "Receipts" {
				continue
			}
			n++
			if tag := reflect.StructTag(strings.Trim(f.Tag.Value, "`")).Get("msgpack"); strings.Split(tag, ",")[0] != "r" {
				t.Errorf("the receipts of %s aren't \"r\" but %q", y.Name.Name, tag)
			}
		}
		return true
	})
	if n != len(storing) {
		t.Errorf("%d kinds of commands have receipts, and those of %d are looked at", n, len(storing))
	}
}

// BenchmarkMayCommand is what the active master looks at before a small file goes
// to the log.
func BenchmarkMayCommand(b *testing.B) {
	key := []byte("0123456789abcdef0123456789abcdef")
	r := &PutObject{Bucket: "files", Path: "data/0001/document-1.php", Pieces: []Piece{{Hash: Hash{1}, Size: 20000}}, Size: 20000, Ticket: 1 << 60, ETag: "0123456789abcdef0123456789abcdef"}
	for _, s := range []string{"node1", "node2"} {
		rc := Receipt{Hash: Hash{1}, Copy: Copy{Server: s, Disk: "6d1b2c1e-5d5c-4c54-9a53-000000000001"}, Size: 20000, At: 1 << 60}
		rc.Prove(key)
		r.Receipts = append(r.Receipts, rc)
	}
	c := NewCommand("put-object", r)
	c.Session, c.Seq = 1, 1
	a := &Asker{Key: &Key{ID: "aa", Roles: []string{"nfs"}}, Proved: func(r *Receipt) bool { return r.Proved(key) }}
	b.ReportAllocs()
	for b.Loop() {
		if err := (&State{}).MayCommand(a, c, ownerAA{}); err != nil {
			b.Fatal(err)
		}
	}
}

type ownerAA struct{ noOwners }

func (ownerAA) Get(uint64) (string, bool) { return "aa", true }
