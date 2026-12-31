package nfs

import (
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/paularlott/sennitfs/internal/client"
)

// What is found of the changes that wait is what going through all of them finds.
func TestNear(t *testing.T) {
	for range 40 {
		f := &file{}
		reach := uint64(1+rand.IntN(40)) * nearPart
		for step := range 3000 {
			switch rand.IntN(40) {
			case 0: // begins to save
				f.saving, f.spans = append(f.saving, f.spans...), nil
			case 1: // saved
				f.jn.base += uint64(len(f.saving))
				f.saving = nil
				f.removed()
			case 2: // the oldest are in
				for n := rand.IntN(1 + len(f.saving)); n > 0; n-- {
					f.saving, f.jn.base = f.saving[1:], f.jn.base+1
				}
				f.removed()
			default:
				for range 1 + rand.IntN(8) {
					n := 4 << 10
					if rand.IntN(20) == 0 {
						n = rand.IntN(3 * nearPart)
					}
					f.append(client.Span{Off: int64(rand.Uint64N(reach)), Data: make([]byte, n)})
				}
			}
			off, n := rand.Uint64N(reach), uint64(rand.IntN(2*nearPart))
			if rand.IntN(10) == 0 {
				n = reach * 2
			}
			end := uint64(0)
			var want, got []client.Span
			for _, l := range [][]client.Span{f.saving, f.spans} {
				for _, x := range l {
					end = max(end, uint64(x.Off)+uint64(len(x.Data)))
					if uint64(x.Off) < off+n && uint64(x.Off)+uint64(len(x.Data)) > off && n > 0 && len(x.Data) > 0 {
						want = append(want, x)
					}
				}
			}
			f.at(off, n, func(x client.Span) {
				if uint64(x.Off) < off+n && uint64(x.Off)+uint64(len(x.Data)) > off && len(x.Data) > 0 {
					got = append(got, x)
				}
			})
			same := len(want) == len(got)
			for k := range want {
				same = same && want[k].Off == got[k].Off && reflect.ValueOf(want[k].Data).Pointer() == reflect.ValueOf(got[k].Data).Pointer()
			}
			if !same || f.end() != end {
				t.Fatalf("step %d: found %d of %d changes, end %d of %d", step, len(got), len(want), f.end(), end)
			}
		}
	}
}

func BenchmarkNear(b *testing.B) {
	f := &file{}
	for range 11_000 {
		f.append(client.Span{Off: rand.Int64N(1<<18) << 12, Data: make([]byte, 4096)})
	}
	for b.Loop() {
		f.at(rand.Uint64N(1<<18)<<12, 4096, func(client.Span) {})
		f.end()
	}
}
