package nfs

import (
	"context"
	"time"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/meta"
)

// punch has a file, which has size bytes, read as zeros from off to end. Chunks
// that are wholly within that go at once, so their room is given back. Of others
// a part is written with zeros, as any other write, but where nothing is stored.
//
// The file's journal stays. What is in it and not in the file yet is put there
// after the holes, if this mount dies: so what was written before to where they
// are has to be saved first.
func (s *store) punch(ctx context.Context, ino, off, end, size, epoch uint64) error {
	if off >= end {
		return nil
	}
	i, err := s.c.Inode(ctx, ino)
	if err != nil {
		return status(err, true)
	}
	n, err := s.c.FileChunk(ctx, i)
	if err != nil {
		return status(err, true)
	}
	cs := uint64(n)
	first, last := (off+cs-1)/cs, end/cs
	if end >= size {
		last = (end + cs - 1) / cs // there is nothing after it to keep
	}
	if first >= last {
		return s.zeros(ctx, ino, off, end, epoch)
	}
	if err := s.zeros(ctx, ino, off, first*cs, epoch); err != nil {
		return err
	}
	if err := s.zeros(ctx, ino, last*cs, end, epoch); err != nil {
		return err
	}
	f := s.use(ino)
	defer s.unuse(f)
	for {
		again, err := s.holes(ctx, f, first, last, cs, epoch)
		if !again {
			return err
		}
	}
}

func (s *store) holes(ctx context.Context, f *file, first, last, cs, epoch uint64) (again bool, _ error) {
	if err := s.hold(ctx, f); err != nil {
		return false, err
	}
	defer func() { <-f.busy }()
	if l, _, ok := s.held(f.ino, first*cs, (last-first)*cs); !ok || len(l) > 0 || s.c.IsDraft(f.ino) {
		if err := s.saveHeld(f); err != nil {
			return false, err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.lock()
	if s.epoch != epoch { // maybe with the locks this was asked for under
		s.mu.Unlock()
		return false, fail(gonfs.NFSStatusJukebox, errAgain)
	}
	f.punch = cancel
	j := f.jn.j
	if j != nil {
		ctx = j.By(ctx, 0) // says nothing of what is in the file
	}
	s.mu.Unlock()
	before := s.c.Remembered(f.ino)
	i, err := s.c.Holes(ctx, f.ino, first, last, time.Now().UnixNano())
	if err == nil && before != nil && s.saved != nil {
		s.saved(before, i)
	}
	s.lock()
	defer s.mu.Unlock()
	f.punch = nil
	switch {
	case err == nil:
		f.saw(i)
		return false, nil
	case s.epoch != epoch:
		return false, fail(gonfs.NFSStatusJukebox, errAgain)
	case j != nil && meta.CodeOf(err) == meta.JournalGone:
		if f.jn.j == j {
			s.taken(f)
		}
		return true, nil
	}
	return false, status(err, true)
}

// zeros writes zeros from off to end, unless that is what is there.
func (s *store) zeros(ctx context.Context, ino, off, end, epoch uint64) error {
	if off >= end {
		return nil
	}
	if l, _, ok := s.held(ino, off, end-off); ok && len(l) == 0 {
		if none, err := s.c.Empty(ctx, ino, off, end-off); err == nil && none {
			return nil
		}
	}
	_, _, err := s.write(ctx, &gonfs.WriteRequest{Cred: &gonfs.Cred{Known: true}, Ino: ino, Off: off, Data: make([]byte, end-off), Epoch: epoch})
	return err
}
