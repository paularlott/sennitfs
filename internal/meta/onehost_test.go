package meta

import (
	"strings"
	"testing"
)

func TestOneHost(t *testing.T) {
	s := func(id, machine, addr string) *Server { return &Server{ID: id, Machine: machine, Addr: addr} }
	for _, x := range []struct {
		what string
		l    []*Server
		want []string // each of these names in one warning
	}{
		{"one each", []*Server{s("a", "a", "10.0.0.1:7710"), s("b", "b", "10.0.0.2:7710")}, nil},
		{"said to be one machine", []*Server{s("a", "m", "10.0.0.1:7710"), s("b", "m", "10.0.0.1:7711")}, nil},
		{"not said", []*Server{s("b", "b", "10.0.0.1:7711"), s("a", "a", "10.0.0.1:7710"), s("c", "c", "10.0.0.2:7710")}, []string{"a, b"}},
		{"two of three say so", []*Server{s("a", "m", "[fd00::1]:1"), s("b", "m", "[fd00::1]:2"), s("c", "c", "[fd00::1]:3")}, []string{"a, b, c"}},
		{"by name, twice", []*Server{s("a", "a", "n1:1"), s("b", "b", "n1:2"), s("c", "c", "n2:1"), s("d", "d", "n2:2")}, []string{"a, b", "c, d"}},
		{"sennit dev", []*Server{s("a", "a", "127.0.0.1:1"), s("b", "b", "127.0.0.1:2"), s("c", "c", "localhost:3"), s("d", "d", "localhost:4"), s("e", "e", "[::1]:3"), s("f", "f", "[::1]:4")}, nil},
	} {
		got := OneHost(x.l)
		if len(got) != len(x.want) {
			t.Errorf("%s: %q", x.what, got)
			continue
		}
		for i, w := range x.want {
			if !strings.Contains(got[i], "servers "+w+" have") {
				t.Errorf("%s: %q doesn't name %s", x.what, got[i], w)
			}
		}
	}
}
