package chunkd

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/paularlott/sennit/internal/chunkstore"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/wire"
)

// openPack opens what a ticket is for: a disk and the number of a pack there.
func (s *Server) openPack(name string) (f *os.File, err error) {
	id, pack, _ := strings.Cut(name, "/")
	n, err := strconv.ParseUint(pack, 10, 32)
	if err != nil {
		return nil, err
	}
	d := s.disk(id)
	if d == nil {
		return nil, errNoDisk
	}
	err = d.use(func(st chunkstore.Store) (e error) { f, e = st.OpenPack(uint32(n)); return e })
	return f, err
}

func (s *Server) registerDirect(mux *http.ServeMux) {
	mux.HandleFunc("GET /chunk/{hash}/direct", func(w http.ResponseWriter, r *http.Request) {
		h, err := chunkstore.ParseHash(r.PathValue("hash"))
		if err == nil && s.passer.Socket == "" {
			err = &meta.Error{Code: meta.Denied, Text: "files can't be given here"}
		}
		if err != nil {
			wire.Fail(w, err)
			return
		}
		var d *chunkstore.Direct
		if _, err = s.find(func(st chunkstore.Store) (e error) { d, e = st.Direct(h); return e }); err != nil {
			wire.Fail(w, err)
			return
		}
		wire.Answer(w, meta.Encode(&chunkstore.Located{Direct: *d, Socket: s.passer.Socket,
			Ticket: s.passer.Ticket(wire.Who(r.Context()), fmt.Sprintf("%s/%d", d.Disk, d.Pack))}))
	})
	wire.Handle(mux, "/chunks/used", func(_ context.Context, u *chunkstore.Used) (any, error) {
		s.reads.Add(u.Reads)
		s.read.Add(u.Bytes)
		for _, x := range u.Chunks {
			s.idle.note(x.Hash, x.Disk)
		}
		return nil, nil
	})
}
