package tree

import (
	"context"
	"fmt"
	"strings"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// Remove removes a file, or a folder with all in it, by its bucket and path. It
// says which it was.
func Remove(ctx context.Context, c *client.Client, p string) (folder bool, err error) {
	bucket, rest, _ := strings.Cut(clean(p), "/")
	if bucket == "" || rest == "" {
		return false, fmt.Errorf("%s is a whole bucket: give a folder or file in it", shown(p))
	}
	b, err := c.Bucket(ctx, bucket)
	if err != nil {
		return false, fmt.Errorf("bucket %s: %w", bucket, err)
	}
	names := strings.Split(rest, "/")
	i, parent := &meta.Inode{Ino: b.Root}, uint64(0)
	for _, name := range names {
		parent = i.Ino
		if i, err = c.Lookup(ctx, parent, name); err != nil {
			if code := meta.CodeOf(err); code == meta.NoEntry || code == meta.NotDir {
				return false, fmt.Errorf("%s isn't there", shown(p))
			}
			return false, fmt.Errorf("%s: %w", shown(p), err)
		}
	}
	last := names[len(names)-1]
	if i.Kind != meta.Dir {
		err = c.Remove(ctx, parent, last, false)
	} else {
		folder, err = true, c.RemoveTree(ctx, parent, i.Ino, last)
	}
	if err != nil {
		return folder, fmt.Errorf("%s: %w", shown(p), err)
	}
	return folder, nil
}
