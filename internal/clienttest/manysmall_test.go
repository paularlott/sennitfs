package clienttest

import (
	"bytes"
	"testing"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// A program that writes here and there without waiting has thousands of small
// changes saved together: more than one change in the cluster takes.
func TestManySmallWrites(t *testing.T) {
	c, cl, _ := setup(t)
	b, err := cl.CreateBucket(t.Context(), &meta.CreateBucket{Name: "large", Copies: 2, ChunkSize: lcs})
	if err != nil {
		t.Fatal(err)
	}
	const pieces, each = 70, 60
	data := random(pieces * lcs)
	i := put(t, cl, b, "f", data)
	var l []client.Span
	for n := range each {
		for p := range pieces {
			s := client.Span{Off: int64(p*lcs + n*lcs/each), Data: random(20)}
			l = append(l, s)
			copy(data[s.Off:], s.Data)
		}
	}
	now, err := cl.WriteAttrs(t.Context(), i.Ino, l, 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content(t, cl, now), data) {
		t.Error("the content is wrong")
	}
	sound(t, c)
}
