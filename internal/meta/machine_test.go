package meta

import "testing"

// What an entry remembers of the servers is forgotten when it changes one.
func TestMachineRemembered(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	x := &tx{b: s.db, dirty: map[string][]byte{}}
	k := key(kServer, []byte("c1"))
	is := func(want string) {
		t.Helper()
		for range 2 {
			if m := x.machine("c1"); m != want {
				t.Fatalf("on %q, not %q", m, want)
			}
		}
	}
	is("")
	x.save(k, &Server{ID: "c1", Machine: "a"})
	is("a")
	x.save(k, &Server{ID: "c1", Machine: "b"})
	is("b")
	x.del(k)
	is("")
}
