// Package tree copies folders within the storage. No content is read or
// written: the new files use the chunks of the old ones.
package tree

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

type Options struct {
	Exclude  Filter
	UID, GID *uint32 // of all that is copied, nil for as in the source
	Delete   bool    // what isn't in the source, but for what is excluded
	All      bool    // also files that seem to be the same
	DryRun   bool    // only Say
	// Say is called for each thing that is copied, changed or deleted, by one at
	// a time.
	Say func(what, path string)
}

type Result struct {
	Files, Folders, Links int // copied
	Bytes                 uint64
	Same                  int // files and links that were there
	Changed               int // that got other attributes only
	Deleted               int
	Gone                  int // from the source meanwhile
}

const (
	folders  = 256 // looked at together
	lists    = 32  // requests at once
	copies   = 8   // of up to batch items each
	batch    = 200
	inoBlock = 4096
)

type copier struct {
	c    *client.Client
	o    Options
	cs   uint64
	to   string // bucket copied to
	base string // path in that

	mu       sync.Mutex
	r        Result
	ino, end uint64
}

// folder is one to be copied.
type folder struct {
	path string // below the one copied
	src  *meta.Inode
	dst  *meta.Inode // nil when it is to be made, and has ino only
	ino  uint64
}

// Copy makes the folder to have what is in from. Both are a bucket and a path.
// What is there with the same size and time is left, as rsync does. If it ends
// early, doing it again goes on.
func Copy(ctx context.Context, c *client.Client, from, to string, o Options) (*Result, error) {
	cs, err := c.ChunkSize(ctx)
	if err != nil {
		return nil, err
	}
	k := &copier{c: c, o: o, cs: uint64(cs)}
	src, rest, err := k.find(ctx, from)
	if err != nil {
		return nil, err
	} else if len(rest) > 0 {
		return nil, fmt.Errorf("%s isn't there", shown(from))
	}
	dst, rest, err := k.find(ctx, to)
	if err != nil {
		return nil, err
	}
	k.to, k.base, _ = strings.Cut(clean(to), "/")
	in, err := k.within(ctx, dst, src)
	if err == nil && !in && len(rest) == 0 {
		in, err = k.within(ctx, src, dst)
	}
	if err != nil {
		return nil, err
	} else if in {
		return nil, fmt.Errorf("one of %s and %s is in the other", shown(from), shown(to))
	}
	first := &folder{src: src, dst: dst}
	if len(rest) > 0 {
		first.dst = nil
	}
	for n, name := range rest {
		k.say("make", path.Join("/", to))
		if o.DryRun {
			break
		}
		i, err := c.Make(ctx, &meta.Make{Parent: dst.Ino, Name: name, Kind: meta.Dir, Mode: 0755})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", strings.Join(rest[:n+1], "/"), err)
		}
		dst, first.ino = i, i.Ino
	}
	// The last ones found come first, so that not all are kept in memory.
	todo := []*folder{first}
	for len(todo) > 0 {
		n := max(len(todo)-folders, 0)
		some := slices.Clone(todo[n:])
		more, err := k.some(ctx, some)
		if err != nil {
			return &k.r, err
		}
		todo = append(todo[:n], more...)
	}
	return &k.r, nil
}

func clean(p string) string { return strings.Trim(path.Clean("/"+p), "/") }

// shown is a path as it is given to sennit cp.
func shown(p string) string {
	bucket, rest, _ := strings.Cut(clean(p), "/")
	return bucket + ":" + rest
}

// find returns the last folder of a path that is there, and the names after it.
func (k *copier) find(ctx context.Context, p string) (*meta.Inode, []string, error) {
	names := strings.Split(clean(p), "/")
	if names[0] == "" {
		return nil, nil, errors.New("give a bucket, or a folder in one")
	}
	b, err := k.c.Bucket(ctx, names[0])
	if err != nil {
		return nil, nil, fmt.Errorf("bucket %s: %w", names[0], err)
	}
	i, err := k.c.Inode(ctx, b.Root)
	if err != nil {
		return nil, nil, err
	}
	for n, name := range names[1:] {
		next, err := k.c.Lookup(ctx, i.Ino, name)
		if meta.CodeOf(err) == meta.NoEntry {
			return i, names[n+1:], nil
		} else if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", shown(p), err)
		}
		if next.Kind != meta.Dir {
			return nil, nil, fmt.Errorf("%s isn't a folder", shown(strings.Join(names[:n+2], "/")))
		}
		i = next
	}
	return i, nil, nil
}

// within says whether i is a folder, or is in it.
func (k *copier) within(ctx context.Context, i, folder *meta.Inode) (bool, error) {
	for i.Ino != folder.Ino {
		if i.Parent == 0 {
			return false, nil
		}
		var err error
		if i, err = k.c.Inode(ctx, i.Parent); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (k *copier) say(what, p string) {
	if k.o.Say != nil {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.o.Say(what, p)
	}
}

func (k *copier) add(fn func(r *Result)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	fn(&k.r)
}

// number returns the number for something new.
func (k *copier) number(ctx context.Context) (uint64, error) {
	if k.o.DryRun {
		return 0, nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ino == k.end {
		var f meta.FirstIno
		if err := k.c.Do(ctx, "inos", &meta.Inos{Count: inoBlock}, &f); err != nil {
			return 0, err
		}
		k.ino, k.end = f.First, f.First+inoBlock
	}
	k.ino++
	return k.ino - 1, nil
}

// each runs fn for all, some at once, and returns the first error.
func each[T any](ctx context.Context, most int, l []T, fn func(context.Context, T) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	slots := make(chan struct{}, most)
	for _, x := range l {
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := fn(ctx, x); err != nil {
				cancel(err)
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// item is one to be made, or to get other attributes.
type item struct {
	meta.CopyItem
	path string
	like *meta.Inode
}

// found is what is to be done in a folder.
type found struct {
	items   []item
	last    *item // for the folder itself, once all is in it
	remove  []*meta.Inode
	folders []*folder
}

// some copies folders without those in them, which are returned.
func (k *copier) some(ctx context.Context, l []*folder) (more []*folder, err error) {
	at := make([]*found, len(l))
	var nr []int
	for n := range l {
		nr = append(nr, n)
	}
	if err := each(ctx, lists, nr, func(ctx context.Context, n int) (err error) {
		at[n], err = k.look(ctx, l[n])
		return err
	}); err != nil {
		return nil, err
	}
	var items, last []item
	for n, f := range at {
		if err := each(ctx, lists, f.remove, func(ctx context.Context, i *meta.Inode) error {
			_, err := k.remove(ctx, l[n].dst.Ino, i, path.Join(l[n].path, i.Name))
			return err
		}); err != nil {
			return nil, err
		}
		items = append(items, f.items...)
		if f.last != nil {
			last = append(last, *f.last)
		}
		more = append(more, f.folders...)
	}
	if err := k.send(ctx, items); err != nil {
		return nil, err
	}
	return more, k.send(ctx, last)
}

func (k *copier) list(ctx context.Context, ino uint64) (l []*meta.Inode, err error) {
	for after := ""; ; {
		p, err := k.c.ReadDir(ctx, ino, after, 2000)
		if err != nil {
			return nil, err
		}
		l = append(l, p.List...)
		if !p.More || len(p.List) == 0 {
			return l, nil
		}
		after = p.List[len(p.List)-1].EntryKey()
	}
}

// attrs is what a copy is to have that differs from what is there. there is nil
// for a new one.
func (k *copier) attrs(src, there *meta.Inode) *meta.Attrs {
	a := &meta.Attrs{UID: k.o.UID, GID: k.o.GID}
	if there == nil {
		if a.UID == nil && a.GID == nil {
			return nil
		}
		return a
	}
	if a.UID == nil {
		a.UID = &src.UID
	}
	if a.GID == nil {
		a.GID = &src.GID
	}
	a.Mode, a.Mtime = &src.Mode, &src.Mtime
	if src.Kind == meta.Symlink {
		a.Mode = &there.Mode
	}
	if *a.UID == there.UID && *a.GID == there.GID && *a.Mode == there.Mode && *a.Mtime == there.Mtime {
		return nil
	}
	return a
}

// look compares a folder with what is there.
func (k *copier) look(ctx context.Context, f *folder) (*found, error) {
	src, err := k.list(ctx, f.src.Ino)
	if meta.CodeOf(err) == meta.Stale {
		k.add(func(r *Result) { r.Gone++ })
		return &found{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("listing %s in the source: %w", path.Join("/", f.path), err)
	}
	there := map[string]*meta.Inode{}
	ino := f.ino
	if f.dst != nil {
		ino = f.dst.Ino
		l, err := k.list(ctx, ino)
		if err != nil {
			return nil, fmt.Errorf("listing %s: %w", path.Join("/", f.path), err)
		}
		for _, i := range l {
			there[i.Name] = i
		}
	}
	out := &found{}
	in := map[string]bool{}
	put := false
	for _, s := range src {
		p := path.Join(f.path, s.Name)
		if k.o.Exclude.Out(p, s.Kind == meta.Dir) {
			continue
		}
		in[s.Name] = true
		d := there[s.Name]
		if d != nil && (d.Kind == meta.Dir) != (s.Kind == meta.Dir) {
			if d.Kind == meta.Dir {
				if !k.o.Delete {
					return nil, fmt.Errorf("%s is a folder, and something else in the source: --delete would replace it", p)
				}
				out.remove = append(out.remove, d)
				put, d = true, nil
			}
		}
		if s.Kind == meta.Dir && d != nil && d.Kind == meta.Dir {
			out.folders = append(out.folders, &folder{path: p, src: s, dst: d})
			continue
		}
		if d != nil && d.Kind == s.Kind && !k.o.All && d.Size == s.Size && d.Target == s.Target && (d.Mtime == s.Mtime || s.Kind == meta.Symlink) {
			if a := k.attrs(s, d); a != nil {
				out.items = append(out.items, item{meta.CopyItem{Ino: d.Ino, Attrs: a}, p, s})
			} else {
				k.add(func(r *Result) { r.Same++ })
			}
			continue
		}
		n, err := k.number(ctx)
		if err != nil {
			return nil, err
		}
		x := item{meta.CopyItem{Ino: n, Parent: ino, Name: s.Name, From: s.Ino, Attrs: k.attrs(s, nil)}, p, s}
		if d != nil {
			x.Replace = d.Ino
		}
		out.items = append(out.items, x)
		put = true
		if s.Kind == meta.Dir {
			out.folders = append(out.folders, &folder{path: p, src: s, ino: n})
		}
	}
	if k.o.Delete {
		for _, name := range slices.Sorted(mapKeys(there)) {
			if d := there[name]; !in[name] && !k.o.Exclude.Out(path.Join(f.path, name), d.Kind == meta.Dir) {
				out.remove = append(out.remove, d)
				put = true
			}
		}
	}
	// What is put in a folder changes its time.
	a := k.attrs(f.src, &meta.Inode{Mtime: f.src.Mtime - 1})
	if f.dst != nil && !put {
		a = k.attrs(f.src, f.dst)
	}
	if a != nil {
		out.last = &item{meta.CopyItem{Ino: ino, Attrs: a}, "", f.src}
		if f.dst != nil && k.attrs(f.src, f.dst) != nil {
			out.last.path = path.Join("/", f.path)
		}
	}
	return out, nil
}

func mapKeys(m map[string]*meta.Inode) func(func(string) bool) {
	return func(yield func(string) bool) {
		for n := range m {
			if !yield(n) {
				return
			}
		}
	}
}

// remove deletes something with all in it but what is excluded, and says
// whether all is gone.
func (k *copier) remove(ctx context.Context, parent uint64, i *meta.Inode, p string) (bool, error) {
	if i.Kind == meta.Dir {
		l, err := k.list(ctx, i.Ino)
		if err != nil {
			return false, fmt.Errorf("listing %s: %w", p, err)
		}
		var mu sync.Mutex
		all := true
		rm := func(ctx context.Context, x *meta.Inode) error {
			q := path.Join(p, x.Name)
			gone := false
			var err error
			if !k.o.Exclude.Out(q, x.Kind == meta.Dir) {
				gone, err = k.remove(ctx, i.Ino, x, q)
			}
			mu.Lock()
			defer mu.Unlock()
			all = all && gone
			return err
		}
		var dirs, others []*meta.Inode
		for _, x := range l {
			if x.Kind == meta.Dir {
				dirs = append(dirs, x)
			} else {
				others = append(others, x)
			}
		}
		if err := errors.Join(each(ctx, lists, others, rm), each(ctx, 1, dirs, rm)); err != nil || !all {
			return false, err
		}
	}
	k.say("delete", p)
	k.add(func(r *Result) { r.Deleted++ })
	if k.o.DryRun {
		return true, nil
	}
	if err := k.c.Remove(ctx, parent, i.Name, i.Kind == meta.Dir); err != nil && meta.CodeOf(err) != meta.NoEntry {
		return false, fmt.Errorf("deleting %s: %w", p, err)
	}
	return true, nil
}

// send makes items that don't need each other.
func (k *copier) send(ctx context.Context, l []item) error {
	var parts [][]item
	from, pieces := 0, uint64(0)
	for n := range l {
		p := uint64(0)
		if x := &l[n]; x.From != 0 && x.like.Kind == meta.File {
			p = (x.like.Size + k.cs - 1) / k.cs
		}
		if n > from && (n-from == batch || pieces+p > meta.MaxPieces) {
			parts = append(parts, l[from:n])
			from, pieces = n, 0
		}
		pieces += p
	}
	if len(l) > from {
		parts = append(parts, l[from:])
	}
	return each(ctx, copies, parts, k.part)
}

func (k *copier) part(ctx context.Context, l []item) error {
	not := map[int]meta.Code{}
	if !k.o.DryRun {
		r := &meta.CopyFiles{}
		for _, x := range l {
			r.Items = append(r.Items, x.CopyItem)
		}
		var out meta.Copied
		if err := k.c.Do(ctx, "copy", r, &out); err != nil {
			return fmt.Errorf("copying %s and others: %w", l[0].path, err)
		}
		for _, x := range out.Not {
			not[x.Item] = x.Code
		}
	}
	for n, x := range l {
		if x.From == 0 { // attributes only
			if x.path != "" && not[n] == meta.OK {
				k.say("change", x.path)
				k.add(func(r *Result) { r.Changed++ })
			}
			continue
		}
		i := x.like
		if c := not[n]; c != meta.OK {
			var err error
			if i, err = k.single(ctx, &x, c); err != nil {
				return fmt.Errorf("copying %s: %w", x.path, err)
			} else if i == nil {
				k.add(func(r *Result) { r.Gone++ })
				continue
			}
		}
		k.say("copy", x.path)
		k.add(func(r *Result) {
			switch i.Kind {
			case meta.File:
				r.Files++
				r.Bytes += i.Size
			case meta.Dir:
				r.Folders++
			default:
				r.Links++
			}
		})
	}
	return nil
}

// single copies a file that couldn't be with others: it is large, was changed
// since, or its content isn't on as many machines as it is to be here. It
// returns nil if the file is gone.
func (k *copier) single(ctx context.Context, x *item, why meta.Code) (*meta.Inode, error) {
	switch {
	case why == meta.Stale:
		return nil, nil
	case why == meta.NoEntry:
		return nil, errors.New("the folder it is to be in was deleted meanwhile")
	case x.like.Kind != meta.File:
		return nil, fmt.Errorf("%w: another made it meanwhile", meta.Err(why))
	}
	b, err := k.c.Bucket(ctx, k.to)
	if err != nil {
		return nil, err
	}
	for try := 0; ; try++ {
		i, err := k.c.Inode(ctx, x.From)
		if meta.CodeOf(err) == meta.Stale {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		made, err := k.c.Join(ctx, b, []uint64{x.From})
		if meta.CodeOf(err) == meta.Changed && try < 5 {
			continue
		} else if err != nil {
			return nil, err
		}
		a := &meta.Attrs{Mode: &i.Mode, UID: &i.UID, GID: &i.GID, Mtime: &i.Mtime, Meta: i.Meta}
		if i.Type != "" {
			a.Type = &i.Type
		}
		if k.o.UID != nil {
			a.UID = k.o.UID
		}
		if k.o.GID != nil {
			a.GID = k.o.GID
		}
		_, err = k.c.Put(ctx, &meta.PutObject{Bucket: k.to, Path: path.Join(k.base, x.path), ETag: i.ETag, Attrs: *a}, made)
		if err != nil {
			k.c.Discard(made)
			return nil, err
		}
		return i, nil
	}
}
