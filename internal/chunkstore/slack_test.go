package chunkstore

import "testing"

// On a disk of 500 GB where much was overwritten, 1,000 packs have deletions in
// 700 others each. Usage is asked for each chunk stored.
func BenchmarkUsageOld(b *testing.B) {
	st, err := Open(b.TempDir(), Options{})
	if err != nil {
		b.Fatal(err)
	}
	s := st.(*store)
	for id := uint32(10); id < 1010; id++ {
		p := &pack{id: id, size: 512 << 20, dels: map[uint32]int64{}}
		for k := range uint32(700) {
			p.dels[10+(id+k)%1000] = 10
		}
		s.packs[id] = p
	}
	for b.Loop() {
		if _, err := st.Usage(); err != nil {
			b.Fatal(err)
		}
	}
	for id := uint32(10); id < 1010; id++ {
		delete(s.packs, id)
	}
	st.Close()
}
