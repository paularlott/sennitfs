package meta

import (
	"encoding/binary"
	"slices"
)

func be8u(b []byte) uint64 { return binary.BigEndian.Uint64(b) }

func chunkKey(h Hash) []byte { return key(kChunk, h[:]) }

func (t *tx) chunk(h Hash) (*Chunk, bool) {
	b, ok := t.get(chunkKey(h))
	if !ok {
		return nil, false
	}
	c := unpackChunk(b)
	c.Hash = h
	return c, true
}

// uses keeps the count of what uses each chunk while an entry changes files.
type uses struct {
	t        *tx
	bucket   uint32
	b        *Bucket // nil if it is gone
	copies   int     // the bucket's target
	writes   int     // and how many of them have to be there now
	short    []Hash
	receipts map[Hash][]Copy
	late     bool
	chunks   map[Hash]*Chunk
	order    []Hash // in the order touched, for the same writes on every master
	added    map[Hash]bool
	missing  []Hash
	sizes    map[Hash]uint32 // as receipts say
	bad      *Error
	machines map[string]string
	shared   bool  // with files of the same bucket, so chunks are stored as well as for those
	at       int64 // when what is added was written, in Unix seconds, 0 for as long ago as it was
}

func (t *tx) newUses(bucket uint32, receipts []Receipt, ticket int64) *uses {
	u := &uses{t: t, bucket: bucket, at: t.now / 1e9, receipts: map[Hash][]Copy{}, chunks: map[Hash]*Chunk{}, added: map[Hash]bool{}, sizes: map[Hash]uint32{}}
	if b, ok := t.bucketByID(bucket); ok {
		u.b, u.copies, u.writes = b, b.Copies, b.Writes()
	}
	u.late = len(receipts) > 0 && (t.now-ticket > t.time.Ticket || ticket < t.info.Rescued)
	for _, r := range receipts {
		u.receipts[r.Hash] = append(u.receipts[r.Hash], r.Copy)
		if r.Size > 0 {
			u.sizes[r.Hash] = r.Size
		}
	}
	return u
}

func (u *uses) chunk(h Hash) *Chunk {
	if c, ok := u.chunks[h]; ok {
		return c
	}
	c := &Chunk{Hash: h}
	if len(u.receipts[h]) > 0 {
		// It was stored for this, as nobody had it, or mostly so.
		if b, ok := u.t.getNew(chunkKey(h)); ok {
			c = unpack[Chunk](b)
			c.Hash = h
		}
	} else if x, ok := u.t.chunk(h); ok {
		c = x
	}
	u.chunks[h] = c
	u.order = append(u.order, h)
	return c
}

func (u *uses) add(h Hash, size uint32) {
	c := u.chunk(h)
	if n := u.sizes[h]; n != 0 && n != size {
		// It would be recorded, and keep others from using the chunk.
		u.bad = errf(Invalid, "chunk %s has %d bytes, not %d", h, n, size)
		return
	}
	if c.Size == 0 {
		c.Size = size
	} else if c.Size != size {
		u.bad = errf(Invalid, "chunk %s has %d bytes, not %d", h, c.Size, size)
		return
	}
	if !u.added[h] {
		u.added[h] = true
		if !u.late {
			for _, cp := range u.receipts[h] {
				u.t.addCopy(c, cp, u.b, nil)
			}
		}
		// Only what is recorded counts, and enough of it for this bucket,
		// whatever others that use the chunk ask for.
		switch {
		case !u.shared && !u.enough(c.Copies, u.writes):
			u.missing = append(u.missing, h)
		case !u.enough(c.Copies, u.copies):
			u.short = append(u.short, h)
		}
	}
	at, found := slices.BinarySearchFunc(c.Uses, u.bucket, func(x Use, b uint32) int { return int(x.Bucket) - int(b) })
	if !found {
		x := Use{Bucket: u.bucket}
		if u.at == 0 {
			for _, o := range c.Uses {
				x.At = max(x.At, o.At)
			}
		}
		c.Uses = slices.Insert(c.Uses, at, x)
	}
	c.Uses[at].N++
	c.Uses[at].At = max(c.Uses[at].At, u.at)
	c.Unused = 0
}

func (u *uses) enough(copies []Copy, n int) bool {
	return u.b == nil || u.t.enough(copies, n, func() int { return u.t.wantOf(u.b, false).Spread })
}

func (u *uses) drop(h Hash) {
	c := u.chunk(h)
	for i := range c.Uses {
		if c.Uses[i].Bucket == u.bucket {
			if c.Uses[i].N--; c.Uses[i].N == 0 {
				c.Uses = slices.Delete(c.Uses, i, i+1)
				if len(c.Uses) == 0 {
					c.Unused = max(u.t.now, 1)
				}
			}
			return
		}
	}
	panic(storeError{errf(Internal, "chunk %s isn't used by bucket %d, but a file has it", h, u.bucket)})
}

func (u *uses) finish() *Error {
	if u.bad != nil {
		return u.bad
	}
	if len(u.missing) > 0 {
		return &Error{Code: NeedChunks, Text: "not stored on enough machines", Chunks: u.missing}
	}
	for _, h := range u.order {
		c := u.chunks[h]
		u.t.save(chunkKey(h), c)
	}
	u.t.short = append(u.t.short, u.short...)
	return nil
}

// machines counts the different machines copies are on.
func (t *tx) machines(copies []Copy) int {
	var seen []string
	for _, c := range copies {
		if m := t.machine(c.Server); m != "" && !slices.Contains(seen, m) {
			seen = append(seen, m)
		}
	}
	return len(seen)
}

// machine is asked for each copy of each chunk of an entry, so one remembers.
func (t *tx) machine(server string) string {
	m, ok := t.on[server]
	if ok {
		return m
	}
	if b, ok := t.get(key(kServer, []byte(server))); ok {
		m = serverOf(b).Machine
	}
	if t.dirty != nil { // others can be read by several at once
		if t.on == nil {
			t.on = map[string]string{}
		}
		t.on[server] = m
	}
	return m
}

func (t *tx) condemned(c Copy) bool {
	_, ok := t.get(condemnedKey(c.Server, c.Stamp))
	return ok
}

func (t *tx) condemn(h Hash, c Copy, size uint32) {
	t.forgive(c)
	t.save(condemnedKey(c.Server, c.Stamp), &Condemned{Hash: h, Disk: c.Disk, At: t.now, Size: size})
	t.leaving(c.Server, c.Disk, int64(size))
}

// forgive takes the record of a condemned copy away, if there is one.
func (t *tx) forgive(c Copy) {
	k := condemnedKey(c.Server, c.Stamp)
	if old, ok := load[Condemned](t, k); ok {
		t.del(k)
		t.leaving(c.Server, old.Disk, -int64(old.Size))
	}
}

// leaving counts the bytes condemned on each disk. To add them up each time that
// is wanted takes seconds after a large bucket was deleted.
func (t *tx) leaving(server, disk string, bytes int64) {
	if bytes == 0 {
		return
	}
	k := leavingKey(server, disk)
	if v, ok := t.get(k); ok {
		bytes += int64(be8u(v))
	}
	if bytes <= 0 {
		t.del(k)
	} else {
		t.put(k, be8(uint64(bytes)))
	}
}

// addCopy records a copy that was just stored, for a bucket if one is given. One
// recorded before on the same machine is condemned in exchange: of the two only
// the new one is known to be there, as a machine that lost power may have lost
// the old. Where there are too few machines and copies share them, only one on
// the same disk goes, or that is in instead. A copy that is condemned already
// is never taken back.
func (t *tx) addCopy(c *Chunk, n Copy, of *Bucket, instead []Stamp) {
	m := t.machine(n.Server)
	if m == "" || t.condemned(n) {
		return
	}
	for _, have := range c.Copies {
		if have.Stamp == n.Stamp {
			return
		}
	}
	for i, have := range c.Copies {
		if t.machine(have.Server) == m && (have.Server == n.Server && have.Disk == n.Disk || slices.Contains(instead, have.Stamp) || !t.shares(c, of)) {
			t.condemn(c.Hash, have, c.Size)
			c.Copies[i] = n
			return
		}
	}
	c.Copies = append(c.Copies, n)
}

// need is how many machines a chunk is to be on: the most any bucket using it
// asks for.
func (t *tx) need(c *Chunk, of func(*Bucket, Use) int) int {
	n := 0
	for _, u := range c.Uses {
		if b, ok := t.asking(u.Bucket); ok {
			n = max(n, of(b, u))
		} else {
			n = max(n, 1) // of a deleted bucket, not purged yet
		}
	}
	return n
}

func addCopies(t *tx, r *AddCopies) (any, *Error) {
	for _, x := range r.Copies {
		c, ok := t.chunk(x.Hash)
		if !ok {
			if t.machine(x.Copy.Server) != "" && !t.condemned(x.Copy) {
				t.condemn(x.Hash, x.Copy, 0)
			}
			continue
		}
		t.addCopy(c, x.Copy, nil, r.Instead)
		t.save(chunkKey(x.Hash), c)
	}
	return nil, nil
}

func loseCopies(t *tx, r *LoseCopies) (any, *Error) {
	for _, x := range r.Copies {
		c, ok := t.chunk(x.Hash)
		if !ok {
			continue
		}
		c.Copies = slices.DeleteFunc(c.Copies, func(h Copy) bool { return h.Stamp == x.Copy.Stamp && h.Server == x.Copy.Server })
		if len(c.Copies) == 0 && !c.Used() {
			t.del(chunkKey(x.Hash))
			continue
		}
		t.save(chunkKey(x.Hash), c)
	}
	return nil, nil
}

func condemn(t *tx, r *Condemn) (any, *Error) {
	done := 0
	for _, x := range r.Items {
		c, ok := t.chunk(x.Hash)
		if !ok || !c.Used() || slices.Contains(x.Keep, x.Drop) {
			continue
		}
		var keep []Copy
		at := -1
		for i, h := range c.Copies {
			if h.Stamp == x.Drop {
				at = i
			} else if slices.Contains(x.Keep, h.Stamp) {
				keep = append(keep, h)
			}
		}
		if at < 0 || t.machines(keep) == 0 || !x.Bad && !t.enoughFor(keep, c) {
			continue
		}
		t.condemn(x.Hash, c.Copies[at], c.Size)
		c.Copies = slices.Delete(c.Copies, at, at+1)
		t.save(chunkKey(x.Hash), c)
		done++
	}
	return done, nil
}

// promote changes only what is due to be archived later than it was.
func promote(t *tx, r *Promote) (any, *Error) {
	out := &Promoted{From: r.From}
	left := MaxPieces
	for _, ino := range r.Inos {
		i, ok := t.inode(ino)
		if ok && i.Kind == File && i.Unlinked == 0 {
			b, ok := t.bucketByID(i.Bucket)
			if !ok || b.Archive == nil {
				return nil, errf(Invalid, "the bucket has no rule for archiving, so nothing in it is archived")
			}
			cs := uint64(t.chunkSize(i))
			for n := (i.Size + cs - 1) / cs; out.From < n; out.From++ {
				if left == 0 {
					return out, nil
				}
				left--
				p, ok := t.piece(ino, out.From)
				if !ok {
					continue
				}
				if p.Size > 0 && t.written(p.Hash, b) {
					out.Hashes = append(out.Hashes, p.Hash)
				}
				for _, l := range p.Layers {
					if t.written(l.Hash, b) {
						out.Hashes = append(out.Hashes, l.Hash)
					}
				}
			}
		}
		out.Files, out.From = out.Files+1, 0
	}
	return out, nil
}

// written has a chunk count as written now, and says whether it was archived.
func (t *tx) written(h Hash, b *Bucket) bool {
	c, ok := t.chunk(h)
	if !ok {
		return false
	}
	for n := range c.Uses {
		if u := &c.Uses[n]; u.Bucket == b.ID && u.At < t.now/1e9 {
			was := t.aged(b, *u)
			u.At = t.now / 1e9
			t.save(chunkKey(h), c)
			return was
		}
	}
	return false
}

// again notes that a piece was written with what it had.
func (u *uses) again(p Piece) {
	see := func(h Hash) {
		c := u.chunk(h)
		for n := range c.Uses {
			if c.Uses[n].Bucket == u.bucket {
				c.Uses[n].At = max(c.Uses[n].At, u.at)
			}
		}
	}
	if p.Size > 0 {
		see(p.Hash)
	}
	for _, l := range p.Layers {
		see(l.Hash)
	}
}

// newest is when a file of the bucket was last written with one of these chunks.
func (u *uses) newest(p Piece) (at int64) {
	see := func(h Hash) {
		for _, x := range u.chunk(h).Uses {
			if x.Bucket == u.bucket {
				at = max(at, x.At)
			}
		}
	}
	if p.Size > 0 {
		see(p.Hash)
	}
	for _, l := range p.Layers {
		see(l.Hash)
	}
	return at
}

func condemnUnused(t *tx, r *CondemnUnused) (any, *Error) {
	for _, h := range r.Hashes {
		c, ok := t.chunk(h)
		if !ok || c.Used() || t.now-c.Unused < t.time.Unused {
			continue
		}
		for _, x := range c.Copies {
			t.condemn(h, x, c.Size)
		}
		t.del(chunkKey(h))
	}
	return nil, nil
}

func condemnLeftovers(t *tx, r *CondemnLeftovers) (any, *Error) {
	for _, x := range r.Copies {
		if c, ok := t.chunk(x.Hash); ok && slices.ContainsFunc(c.Copies, func(h Copy) bool { return h.Stamp == x.Copy.Stamp }) {
			continue
		}
		if !t.condemned(x.Copy) {
			t.condemn(x.Hash, x.Copy, 0)
		}
	}
	return nil, nil
}

func deleted(t *tx, r *Deleted) (any, *Error) {
	for _, x := range r.Copies {
		t.forgive(x.Copy)
	}
	return nil, nil
}

func putServer(t *tx, r *PutServer) (any, *Error) {
	if r.Server.ID == "" || r.Server.Machine == "" {
		return nil, errf(Invalid, "server")
	}
	k := key(kServer, []byte(r.Server.ID))
	if old, ok := load[Server](t, k); ok {
		r.Server.Draining, r.Server.DrainDisks = old.Draining, old.DrainDisks
		r.Server.Tags, r.Server.DiskTags = old.Tags, old.DiskTags
	}
	t.save(k, &r.Server)
	return nil, nil
}

func drainServer(t *tx, r *DrainServer) (any, *Error) {
	k := key(kServer, []byte(r.ID))
	s, ok := load[Server](t, k)
	if !ok {
		return nil, errf(NoEntry, "server %s", r.ID)
	}
	if r.Disk == "" {
		s.Draining = r.Drain
		t.save(k, s)
		return nil, nil
	}
	id := ""
	for _, d := range s.Disks {
		if d.ID == r.Disk || d.Path == r.Disk {
			id = d.ID
		}
	}
	// One that is gone can still be taken off the list.
	if id == "" && !r.Drain && slices.Contains(s.DrainDisks, r.Disk) {
		id = r.Disk
	}
	if id == "" {
		return nil, errf(NoEntry, "disk %s on %s", r.Disk, r.ID)
	}
	s.DrainDisks = slices.DeleteFunc(s.DrainDisks, func(x string) bool { return x == id })
	if r.Drain {
		s.DrainDisks = append(s.DrainDisks, id)
		slices.Sort(s.DrainDisks)
	}
	t.save(k, s)
	return nil, nil
}

func forgetServer(t *tx, r *ForgetServer) (any, *Error) {
	used := false
	t.scan(key(kChunk), nil, true, func(_, v []byte) bool {
		var c Chunk
		if err := Decode(v, &c); err != nil {
			panic(storeError{err})
		}
		used = slices.ContainsFunc(c.Copies, func(x Copy) bool { return x.Server == r.ID })
		return !used
	})
	if used {
		return nil, errf(NotEmpty, "server %s still has copies", r.ID)
	}
	var keys [][]byte
	for _, of := range []byte{kCondemned, kLeaving} {
		t.scan(key(of, []byte(r.ID), []byte{0}), nil, false, func(k, _ []byte) bool { keys = append(keys, k); return true })
	}
	for _, k := range keys {
		t.del(k)
	}
	t.del(key(kServer, []byte(r.ID)))
	return nil, nil
}
