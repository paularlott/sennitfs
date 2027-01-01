package nfs

import (
	"testing"

	"github.com/paularlott/sennitfs/internal/client"
)

// What was trimmed is gone from memory, although the list it was in is still used.
// What a save is reading stays as it is.
func TestTrimLetsGo(t *testing.T) {
	span := func(off int64) client.Span { return client.Span{Off: off, Data: make([]byte, 10)} }
	s, f := &store{room: make(chan struct{})}, &file{bytes: 20, saveN: 20}
	f.saving, f.spans = []client.Span{span(0), span(10)}, []client.Span{span(20), span(30)}
	s.total = 40
	saving, spans := f.saving, f.spans
	s.trim(f, 3)
	if len(f.saving) != 0 || len(f.spans) != 1 || f.bytes != 10 || f.saveN != 0 || s.total != 10 {
		t.Fatal("left:", len(f.saving), len(f.spans), f.bytes, f.saveN, s.total)
	}
	if spans[0].Data != nil || spans[1].Data == nil {
		t.Error("the trimmed one's data is still there, or another's is gone")
	}
	if saving[0].Data == nil || saving[1].Data == nil {
		t.Error("a save's data was taken from it")
	}
}
