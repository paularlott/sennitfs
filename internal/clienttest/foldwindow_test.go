package clienttest

import (
	"bytes"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A disk of a virtual machine is changed and read in small parts everywhere, for
// hours. Whoever does it knows where all is, also after pieces with many layers
// were made one chunk again. To ask the master for a whole window after each of
// those took it 10 ms and more, and made reads and writes 15 times as slow.
func TestFoldsAreRemembered(t *testing.T) {
	c, b := layered(t, "vms", lcs)
	cl := c.remembering("vm", 1000)
	defer cl.Close()
	i, err := cl.Make(t.Context(), &meta.Make{Parent: b.Root, Name: "disk", Kind: meta.File, Mode: 0640})
	if err != nil {
		t.Fatal(err)
	}
	const size, block = 40 * lcs, 4 << 10
	model := random(size)
	if _, err := cl.WriteAt(t.Context(), i.Ino, []client.Span{{Data: slices.Clone(model)}}, 0); err != nil {
		t.Fatal(err)
	}
	var folds, asked atomic.Int64
	c.Fail = func(what string) error {
		switch what {
		case "command:fold":
			folds.Add(1)
		case "query:pieces": // one for each fold is of that piece only
			asked.Add(1)
		}
		return nil
	}
	var mu sync.RWMutex
	for round := range 60 {
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 40 {
					off := rand.IntN(size/block) * block
					p := make([]byte, block)
					mu.RLock()
					_, _, err := cl.ReadAt(t.Context(), i.Ino, p, int64(off))
					same := bytes.Equal(p, model[off:off+block])
					mu.RUnlock()
					if err != nil && err != io.EOF || !same {
						t.Errorf("round %d: at %d: same %v, %v", round, off, same, err)
						return
					}
				}
			})
		}
		for range 4 {
			var spans []client.Span
			for range 32 {
				spans = append(spans, client.Span{Off: int64(rand.IntN((size-block)/512) * 512), Data: random(block)})
			}
			mu.Lock()
			for _, s := range spans {
				copy(model[s.Off:], s.Data)
			}
			_, err := cl.WriteAt(t.Context(), i.Ino, spans, 0)
			mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
		}
		if wg.Wait(); t.Failed() {
			return
		}
	}
	time.Sleep(100 * time.Millisecond) // for those on their way
	t.Logf("%d folds, asked %d times where pieces are", folds.Load(), asked.Load())
	if folds.Load() < 20 {
		t.Error("this shows little")
	}
	if n := asked.Load(); n > folds.Load()*5/4+5 {
		t.Errorf("asked %d times for %d folds", n, folds.Load())
	}
	now, err := c.Client("fresh").Inode(t.Context(), i.Ino)
	if err != nil || !bytes.Equal(content(t, c.Client("fresh2"), now), model) {
		t.Fatal("content differs for another", err)
	}
	sound(t, c)
}
