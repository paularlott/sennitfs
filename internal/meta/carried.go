package meta

import (
	"encoding/binary"
	"slices"
	"strconv"

	"github.com/paularlott/sennit/internal/chunkstore"
)

// A few KB that somebody waits for needn't go to chunk servers first: they can
// be in the log entry that uses them. That is one round trip less. Before the
// entry counts, a majority of the masters has it, and so the content. The active
// master allows it when that is on as many machines as the bucket's writes wait
// for, and refuses it otherwise, as for a bucket with rules by tags.
//
// Such a chunk is carried: it has a record like any other, and its content is
// here in the state. Mostly it isn't needed for long, as the piece it is a layer
// of is folded. What is still used after some seconds the active master has
// stored on chunk servers, and only once enough of them have it, it goes here.

const (
	// Masters is the server in a Copy that says that the masters have a chunk. The
	// disk is then the file by which it can be asked for.
	Masters = "@masters"
	// MaxCarry is the most content in one change.
	MaxCarry = 64 << 10
)

func carriedKey(h Hash) []byte { return key(kCarried, h[:]) }
func carriedAt(c *Chunk) []byte {
	return key(kCarriedAt, be8(uint64(c.CarriedAt)), c.Hash[:])
}

// carry takes in the content of a chunk if it came with this entry.
func (u *uses) carry(c *Chunk) {
	d, ok := u.t.carry[c.Hash]
	if !ok || c.Carried > 0 || len(d) != int(c.Size) {
		return
	}
	c.Carried, c.CarriedAt = u.t.carryOn, max(u.t.now, 1)
	if !u.carried(c) {
		c.Carried, c.CarriedAt = 0, 0
		// It may have copies in its record, but nobody looked whether they are there.
		u.missing = append(u.missing, c.Hash)
		return
	}
	u.t.put(carriedKey(c.Hash), d)
	u.t.put(carriedAt(c), []byte{})
	u.t.info.Carried += uint64(len(d))
}

// carried says whether the masters have a chunk, on enough machines for the
// bucket.
func (u *uses) carried(c *Chunk) bool {
	return c.Carried > 0 && (u.b == nil || c.Carried >= u.writes && u.t.wantOf(u.b, false).Plain())
}

// putDown takes a chunk's content out of the state.
func (t *tx) putDown(c *Chunk) {
	t.del(carriedKey(c.Hash))
	t.del(carriedAt(c))
	t.info.Carried -= uint64(c.Size)
	c.Carried, c.CarriedAt = 0, 0
}

// dropCarried is for chunks that were stored on chunk servers meanwhile. Those
// that aren't there well enough for a write to count stay.
func dropCarried(t *tx, r *DropCarried) (any, *Error) {
	n := 0
	for _, h := range r.Hashes {
		c, ok := t.chunk(h)
		if !ok || c.Carried == 0 || len(c.Copies) == 0 || slices.ContainsFunc(c.Uses, func(u Use) bool {
			b, ok := t.asking(u.Bucket)
			return ok && !t.enough(c.Copies, b.Writes(), func() int { return t.wantOf(b, false).Spread })
		}) {
			continue
		}
		t.putDown(c)
		t.save(chunkKey(h), c)
		if !t.enoughFor(c.Copies, c) {
			t.short = append(t.short, h)
		}
		n++
	}
	return n, nil
}

// carriedCopy is what a reader of a file is told of a chunk the masters have.
func carriedCopy(ino uint64) Copy {
	return Copy{Server: Masters, Disk: strconv.FormatUint(ino, 10)}
}

// CarriedCopy is where a chunk is that was sent along with a change of a file.
func CarriedCopy(ino uint64) Copy { return carriedCopy(ino) }

// Carrier returns the file by which to ask the masters for a chunk, 0 if this
// copy isn't theirs.
func (c Copy) Carrier() uint64 {
	if c.Server != Masters {
		return 0
	}
	ino, _ := strconv.ParseUint(c.Disk, 10, 64)
	return ino
}

// Carried returns the content of a chunk of a file that the masters have.
func (v *View) Carried(ino uint64, h Hash) (*CarriedReply, error) {
	i, err := v.t.file(ino)
	if err != nil {
		return nil, err
	}
	c, ok := v.t.chunk(h)
	if ok && c.Carried > 0 && slices.ContainsFunc(c.Uses, func(u Use) bool { return u.Bucket == i.Bucket }) {
		if b, ok := v.t.get(carriedKey(h)); ok {
			return &CarriedReply{Data: b}, nil
		}
	}
	return nil, errf(Changed, "the masters don't have chunk %s any more", h)
}

// Content returns what the masters have of a chunk, nil if nothing.
func (v *View) Content(h Hash) []byte {
	b, _ := v.t.get(carriedKey(h))
	return b
}

// OldCarried returns chunks the masters have had since before a time, those they
// had for longest first.
func (v *View) OldCarried(before int64, max int) (l []Hash) {
	v.t.scan(key(kCarriedAt), nil, false, func(k, _ []byte) bool {
		if int64(binary.BigEndian.Uint64(k[1:])) >= before || len(l) >= max {
			return false
		}
		l = append(l, Hash(k[9:]))
		return true
	})
	return l
}

func (t *tx) takeCarry(c *Command) {
	if len(c.Carry) == 0 {
		return
	}
	t.carry, t.carryOn = map[Hash][]byte{}, c.CarryOn
	for _, d := range c.Carry {
		t.carry[chunkstore.Sum(d)] = d
	}
}
