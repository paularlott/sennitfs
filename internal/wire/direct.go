package wire

import (
	"context"
	"net/http"
	"os"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
)

// A client on the same machine as a chunk server needn't ask it for each block. It
// asks once how a chunk is stored, is given the open file that it is in, and reads
// that itself. The question goes the usual way, so who may ask is as for any
// chunk. The file comes over a socket of the machine, to who shows a ticket from
// the answer.
//
// All chunks of a file can be read then, not only those whose hash is known. So
// only those get one who could open the file themselves, or have the cluster key:
// see Passer.

// Direct asks how a chunk is stored.
func (r *Remote) Direct(ctx context.Context, from meta.Address, h meta.Hash) (*chunkstore.Located, error) {
	b, err := r.Caller.Bytes(ctx, http.MethodGet, from.Addr, "/chunk/"+h.String()+"/direct", nil)
	if err != nil {
		return nil, err
	}
	d := &chunkstore.Located{}
	if err := meta.Decode(b, d); err != nil {
		return nil, err
	}
	if !d.Good() {
		return nil, chunkstore.ErrCorrupt
	}
	return d, nil
}

// OpenPack gets the file that a chunk is in.
func (r *Remote) OpenPack(ctx context.Context, d *chunkstore.Located) (*os.File, error) {
	return takeFile(ctx, d.Socket, d.Ticket)
}

func (r *Remote) Used(ctx context.Context, to meta.Address, u *chunkstore.Used) error {
	return r.Caller.Call(ctx, to.Addr, "/chunks/used", u, nil)
}
