package clienttest

import (
	"bytes"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// Many read a disk while it is changed. No read gives anything older than what
// was written before it began, and none has to ask the master for a whole window
// as the file is at another version than the window for a moment.
func TestReadWhileSaved(t *testing.T) {
	c, b := layered(t, "vms", lcs)
	cl := c.remembering("vm", 1000)
	defer cl.Close()
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "disk", Kind: meta.File, Mode: 0640})
	if err != nil {
		t.Fatal(err)
	}
	const size, block = 40 * lcs, 4 << 10
	if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Data: make([]byte, size)}}, 0); err != nil {
		t.Fatal(err)
	}
	var folds, asked atomic.Int64
	c.Fail = func(what string) error {
		switch what {
		case "command:fold":
			folds.Add(1)
		case "query:pieces":
			asked.Add(1)
		}
		return nil
	}
	var begun, done [size / block]atomic.Uint64 // the last number written to each
	stop := make(chan struct{})
	var reads atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			p := make([]byte, block)
			for {
				select {
				case <-stop:
					return
				default:
				}
				at := rand.IntN(size / block)
				least := done[at].Load()
				_, _, err := cl.ReadAt(t.Context(), i.Ino, p, int64(at*block))
				most := begun[at].Load()
				n := binary.BigEndian.Uint64(p)
				if err != nil && err != io.EOF || n < least || n > most || !bytes.Equal(p, bytes.Repeat(p[:8], block/8)) {
					t.Errorf("block %d has %d, not %d to %d: %v", at, n, least, most, err)
					return
				}
				reads.Add(1)
			}
		})
	}
	const saves = 300
	for n := range uint64(saves) {
		var spans []client.Span
		ats := map[int]bool{}
		for range 40 {
			ats[rand.IntN(size/block)] = true
		}
		for at := range ats {
			begun[at].Store(n + 1)
			spans = append(spans, client.Span{Off: int64(at * block), Data: bytes.Repeat(binary.BigEndian.AppendUint64(nil, n+1), block/8)})
		}
		if _, err := cl.WriteAt(t.Context(), i.Ino, spans, 0); err != nil {
			t.Error(err)
			break
		}
		for at := range ats {
			done[at].Store(n + 1)
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("%d reads, %d saves, %d folds, asked %d times where pieces are", reads.Load(), saves, folds.Load(), asked.Load())
	if n := asked.Load(); n > folds.Load()*5/4+saves/20 {
		t.Errorf("asked %d times", n)
	}
	sound(t, c)
}
