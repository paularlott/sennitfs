package client

import (
	"cmp"
	"context"
	"slices"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Holes takes the content out of the pieces of a file from first on, before last.
// They then read as zeros and take no room. The file stays as long as it is.
func (c *Client) Holes(ctx context.Context, ino, first, last uint64, mtime int64) (*meta.Inode, error) {
	if err := c.settle(ctx, ino); err != nil {
		return nil, err
	}
	cs, err := c.cut(ctx, ino)
	if err != nil {
		return nil, err
	}
	for try := 0; first < last; {
		n := min(last-first, meta.MaxPieces)
		r, _, err := c.large.places(ctx, ino, first, int(n), cs, try > 0)
		if err != nil {
			return nil, err
		}
		var swaps []meta.Swap
		var gone []uint64
		for _, p := range within(r.Places, first, first+n-1) {
			swaps = append(swaps, meta.Swap{Idx: p.Piece.Idx, Old: p.Piece.ID()})
			gone = append(gone, p.Piece.Idx)
		}
		if len(swaps) > 0 {
			before := c.mem.places(ino)
			var done meta.Patched
			var ch *change
			known := func() {
				ch = &change{i: &done.Inode, was: done.Was, holes: gone, s: &stored{}}
				c.large.changed(ch)
			}
			t, at, err := c.do(ctx, "patch", &meta.Patch{Ino: ino, Swaps: swaps, Mtime: mtime, By: byOf(ctx)}, &done, &extra{done: known})
			if meta.CodeOf(err) == meta.Changed && try < 200 {
				try++ // another changed one of them just now
				continue
			}
			if err != nil {
				return nil, err
			}
			c.mem.got(t, at, func() {
				if before != nil && before.Inode.Data == done.Was {
					c.mem.putPlaces(ch.on(before), at)
				} else {
					c.mem.putInode(&done.Inode, at)
				}
			})
		}
		first, try = first+n, 0
	}
	return c.Inode(ctx, ino)
}

// Empty says whether nothing is stored of a part of a file, so that it is zeros.
func (c *Client) Empty(ctx context.Context, ino, off, n uint64) (bool, error) {
	cs, err := c.cut(ctx, ino)
	if err != nil || n == 0 {
		return n == 0, err
	}
	first, last := off/uint64(cs), (off+n-1)/uint64(cs)
	r, _, err := c.large.places(ctx, ino, first, int(last-first+1), cs, false)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(within(r.Places, first, last), func(p meta.Place) bool {
		return p.Piece.Idx*uint64(cs)+uint64(p.Piece.End()) > off
	}), nil
}

// without is places but for those of some pieces.
func without(l []meta.Place, holes []uint64) []meta.Place {
	return slices.DeleteFunc(l, func(p meta.Place) bool {
		_, ok := slices.BinarySearchFunc(holes, p.Piece.Idx, func(a, b uint64) int { return cmp.Compare(a, b) })
		return ok
	})
}
