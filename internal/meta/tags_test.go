package meta

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Two fields of a record with the same name in msgpack lose one of them, without
// an error. It happens when two branches are merged.
func TestTagsOnce(t *testing.T) {
	files, _ := filepath.Glob("../*/*.go")
	n := 0
	for _, f := range files {
		p, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(p, func(x ast.Node) bool {
			st, ok := x.(*ast.StructType)
			if !ok {
				return true
			}
			seen := map[string]bool{}
			for _, d := range st.Fields.List {
				if d.Tag == nil {
					continue
				}
				name, _, _ := strings.Cut(reflect.StructTag(strings.Trim(d.Tag.Value, "`")).Get("msgpack"), ",")
				if name == "" || name == "-" {
					continue
				}
				if n++; seen[name] {
					t.Errorf("%s: %q is there twice", f, name)
				}
				seen[name] = true
			}
			return true
		})
	}
	if n < 100 {
		t.Error("only", n, "tags were found")
	}
}
