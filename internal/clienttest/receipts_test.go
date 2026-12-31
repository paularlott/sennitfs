package clienttest

import (
	"bytes"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/meta"
)

// While chunk servers and masters come and go, receipts can be too old several
// times in a row. The write goes on for as long as any other would.
func TestReceiptsRefusedAgainAndAgain(t *testing.T) {
	c, cl, b := setup(t)
	data := random(3000)
	h := meta.Hash(chunkstore.Sum(data))
	refused := 0
	c.Fail = func(what string) error {
		if strings.HasPrefix(what, "command:") && what != "command:session-open" && refused < 9 {
			refused++
			return &meta.Error{Code: meta.NeedChunks, Text: "receipts that aren't good any more", Chunks: []meta.Hash{h}}
		}
		return nil
	}
	i := put(t, cl, b, "f", data)
	c.Fail = nil
	if refused != 9 {
		t.Error("refused", refused, "times")
	}
	if !bytes.Equal(content(t, c.Client("fresh"), i), data) {
		t.Error("content differs")
	}
}
