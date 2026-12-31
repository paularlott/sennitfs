package tree

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// Promoted is what Promote did.
type Promoted struct {
	Files  int
	Chunks int // that were archived
}

// Promote has a file, or all files in a folder, count as written now, so that
// what of them was archived goes back. A path is a bucket and what is in it.
func Promote(ctx context.Context, c *client.Client, p string) (Promoted, error) {
	var out Promoted
	names := strings.Split(clean(p), "/")
	if names[0] == "" {
		return out, errors.New("give a bucket, or what is in one")
	}
	b, err := c.Bucket(ctx, names[0])
	if err != nil {
		return out, fmt.Errorf("bucket %s: %w", names[0], err)
	}
	if b.Archive == nil {
		return out, fmt.Errorf("bucket %s has no rule for archiving, so nothing in it is archived", b.Name)
	}
	i, err := c.Inode(ctx, b.Root)
	for _, name := range names[1:] {
		if err == nil {
			i, err = c.Lookup(ctx, i.Ino, name)
		}
	}
	if err != nil {
		return out, fmt.Errorf("%s: %w", shown(p), err)
	}
	var files []uint64
	send := func() error {
		for from := uint64(0); len(files) > 0; {
			var did meta.Promoted
			if err := c.Do(ctx, "promote", &meta.Promote{Inos: files, From: from}, &did); err != nil {
				return err
			}
			files, from = files[did.Files:], did.From
			out.Files, out.Chunks = out.Files+did.Files, out.Chunks+len(did.Hashes)
		}
		return nil
	}
	folders := []uint64{}
	add := func(i *meta.Inode) error {
		switch i.Kind {
		case meta.Dir:
			folders = append(folders, i.Ino)
		case meta.File:
			if files = append(files, i.Ino); len(files) >= meta.MaxCopy {
				return send()
			}
		}
		return nil
	}
	if err := add(i); err != nil {
		return out, err
	}
	for len(folders) > 0 {
		dir := folders[len(folders)-1]
		folders = folders[:len(folders)-1]
		for after := ""; ; {
			l, err := c.ReadDir(ctx, dir, after, page)
			if meta.CodeOf(err) == meta.NoEntry || meta.CodeOf(err) == meta.Stale {
				break // deleted meanwhile
			} else if err != nil {
				return out, err
			}
			for _, i := range l.List {
				if err := add(i); err != nil {
					return out, err
				}
			}
			if !l.More || len(l.List) == 0 {
				break
			}
			after = l.List[len(l.List)-1].EntryKey()
		}
	}
	return out, send()
}
