package nfs

import (
	"context"
	"sync"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// A bucket's quota is kept to here, before a write is taken. Once a program was
// told that something is written it has to be saved, so the masters don't refuse
// that any more. What several servers take within quotaFresh, and haven't saved,
// can be more than there is room for.

const (
	quotaFresh = time.Second      // for buckets that have one
	quotaNew   = 10 * time.Second // to learn that one was set
	quotaAgain = 100 * time.Millisecond
)

type quotas struct {
	mu      sync.Mutex
	at      time.Time
	buckets map[uint32]*quota
}

type quota struct {
	most, has int64 // has includes what isn't saved here yet
}

// size is how large a file is, as far as is known here and from l, with what isn't saved yet, and of that what is.
// s.mu is held.
func (f *file) size(l ...*meta.Inode) (all, saved uint64, bucket uint32) {
	at := uint64(0)
	for _, i := range append(l, f.known, f.last) {
		if i != nil && i.Version >= at {
			at, saved, bucket = i.Version, i.Size, i.Bucket
		}
	}
	if f.draft {
		saved = 0
	}
	return max(saved, f.end()), saved, bucket
}

// room says whether a file, which is i or was a moment ago, may have bytes up to
// end.
func (q *quotas) room(ctx context.Context, s *store, f *file, i *meta.Inode, end uint64) error {
	s.lock()
	size, _, _ := f.size(i)
	s.mu.Unlock()
	if end <= size {
		return nil
	}
	grow := int64(end - size)
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		b, age := q.buckets[i.Bucket], time.Since(q.at)
		fits := b == nil || b.has+grow <= b.most
		if q.buckets != nil && (b == nil && age < quotaNew || b != nil && fits && age < quotaFresh || !fits && age < quotaAgain) {
			if !fits {
				return &meta.Error{Code: meta.Quota, Text: "the bucket is full"}
			}
			if b != nil {
				b.has += grow
			}
			return nil
		}
		if err := q.learn(ctx, s); err != nil {
			return err
		}
	}
}

// learn asks for all buckets anew. q.mu is held.
func (q *quotas) learn(ctx context.Context, s *store) error {
	l, err := s.c.Buckets(ctx)
	if err != nil {
		return err
	}
	q.at, q.buckets = time.Now(), map[uint32]*quota{}
	for _, b := range l {
		if b.Quota > 0 {
			q.buckets[b.ID] = &quota{int64(b.Quota), b.Bytes + b.OldBytes}
		}
	}
	if len(q.buckets) == 0 {
		return nil
	}
	s.lock()
	defer s.mu.Unlock()
	for _, f := range s.files {
		if !f.dirty() {
			continue
		}
		all, saved, bucket := f.size()
		if b := q.buckets[bucket]; b != nil {
			b.has += int64(all - saved)
		}
	}
	return nil
}
