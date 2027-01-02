// Package send makes a folder of one cluster the same as one of another. What
// changed is found by comparing two snapshots, so nothing else is looked at.
//
// The folder sent to says which snapshots of the source it was made from: one
// when all went well. If sending was cut short it can have things of each that
// was begun with, and then it is compared with all of them.
package send

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

type Options struct {
	// Replace allows a folder that has something else in it, which is deleted.
	Replace bool
	// All compares all with what is there by size and time, not only what changed.
	All bool
	// UID and GID are of all that is there, nil for as in the source.
	UID, GID *uint32
	// Snapshot of the source is sent, or its newest with Latest. Without one, one
	// is made and kept until the next time, which takes a key that may do that.
	Snapshot string
	// Keep has a snapshot made of what was sent to, for so long.
	Keep time.Duration
	// Say is called for each thing that is sent or deleted, by several at once.
	Say func(what, path string)
}

type Result struct {
	Files, Folders, Others int // sent
	Changed                int // of which only some parts were sent, or only what is known of them
	Deleted                int
	Same                   int   // looked at, and as they should be
	Bytes                  int64 // read here to be sent
	Whole                  bool  // all was compared
	Snapshot               string
	// Again says that this snapshot had been sent before, so nothing was compared.
	Again bool
	// NotKept is why there is no snapshot at the other end.
	NotKept error
}

// Latest stands for the newest snapshot there is.
const Latest = "latest"

// markKey is where the folder sent to keeps its mark.
const markKey = "sennit-sent"

// mark says what a folder was made from.
type mark struct {
	ID   string   `json:"id"`   // of this pair, which the snapshots have as well
	From string   `json:"from"` // the bucket and folder
	Of   []string `json:"of"`   // snapshots, more than one if some weren't finished
	Part bool     `json:"part"` // the first of all wasn't finished
	// Made is when those of Of were. Another can get the name of one that is gone.
	Made map[string]int64 `json:"made,omitempty"`
	// Owner is what all in it was given: see Options.owner.
	Owner string `json:"owner,omitempty"`
}

// owner is for the mark: when it is another than before, all has to be looked at.
func (o *Options) owner() string {
	if o.UID == nil && o.GID == nil {
		return ""
	}
	s := ""
	if o.UID != nil {
		s = fmt.Sprint(*o.UID)
	}
	if s += ":"; o.GID != nil {
		s += fmt.Sprint(*o.GID)
	}
	return s
}

// owned is what something of the source is to be like there.
func (s *sender) owned(i *meta.Inode) *meta.Inode {
	if i == nil || s.o.UID == nil && s.o.GID == nil {
		return i
	}
	x := *i
	if s.o.UID != nil {
		x.UID = *s.o.UID
	}
	if s.o.GID != nil {
		x.GID = *s.o.GID
	}
	return &x
}

// theLock is had by who sends to a folder.
var theLock = meta.Lock{Owner: "send", End: 1 << 62, Exclusive: true}

const (
	workers = 32
	walkers = 16
	bigSize = 8 << 20 // larger files are sent two at a time
	maxOf   = 6
)

type sender struct {
	src, dst *client.Client
	o        Options
	bucket   string // sent from
	base     string // the folder in it, "" or ending in "/"
	to       *meta.Bucket
	new, old string // snapshots
	whole    bool

	slots, big, walks chan struct{}

	files, folders, others, changed, deleted, same, bytes atomic.Int64
}

func split(p string) (bucket, rest string) {
	bucket, rest, _ = strings.Cut(strings.Trim(path.Clean("/"+p), "/"), "/")
	return bucket, rest
}

// Send makes the folder to of another cluster have what is in from, both a
// bucket and a path. The bucket has to be there.
func Send(ctx context.Context, src, dst *client.Client, from, to string, o Options) (*Result, error) {
	s := &sender{src: src, dst: dst, o: o, slots: make(chan struct{}, workers), big: make(chan struct{}, 2), walks: make(chan struct{}, walkers)}
	var folder string
	s.bucket, folder = split(from)
	if folder != "" {
		s.base = folder + "/"
	}
	b, err := src.Bucket(ctx, s.bucket)
	if err != nil {
		return nil, fmt.Errorf("the source: %w", err)
	}
	name, below := split(to)
	if s.to, err = dst.Bucket(ctx, name); err != nil {
		return nil, fmt.Errorf("the destination: %w", err)
	}
	at, err := s.root(ctx, below)
	if err != nil {
		return nil, fmt.Errorf("the destination: %w", err)
	}
	if err := dst.Lock(ctx, at.Ino, theLock); err != nil {
		if meta.CodeOf(err) == meta.Locked {
			return nil, errors.New("something is being sent there already. If that was cut off it is forgotten within a minute")
		}
		return nil, fmt.Errorf("the destination: %w", err)
	}
	defer dst.Unlock(context.WithoutCancel(ctx), at.Ino, theLock)

	m, err := s.mark(ctx, at, s.bucket+"/"+s.base)
	if err != nil {
		return nil, err
	}
	was, err := s.of(ctx, m)
	if err != nil {
		return nil, err
	}
	other := m.Owner != o.owner()
	s.whole = o.All || m.Part || other || len(was) == 0 || len(was) >= maxOf

	snap, err := s.snapshot(ctx, m.ID)
	if meta.CodeOf(err) == meta.Denied {
		return nil, fmt.Errorf("creating a snapshot of the source: %w. An existing one can be used with --snapshot", err)
	} else if err != nil {
		return nil, fmt.Errorf("a snapshot of the source: %w", err)
	}
	s.new = snap.Name
	begun := *m
	begun.Made = map[string]int64{s.new: snap.At}
	for _, name := range was {
		if at, ok := m.Made[name]; ok {
			begun.Made[name] = at
		}
	}
	if begun.Of = slices.Clone(was); !slices.Contains(was, s.new) {
		begun.Of = append(begun.Of, s.new)
	}
	begun.Part = m.Part || other || len(was) == 0
	begun.Owner = o.owner()
	if at, err = s.save(ctx, at, at.Meta, &begun); err != nil {
		return nil, fmt.Errorf("the destination: %w", err)
	}

	top := func() (uint64, error) {
		i, err := src.Path(ctx, s.bucket, b.SnapshotFolder()+"/"+s.new+"/"+s.base)
		if err != nil {
			return 0, err
		}
		return i.Ino, nil
	}
	again := !s.whole && len(was) == 1 && was[0] == s.new
	if s.whole {
		err = s.walk(ctx, "", sync.OnceValues(top), at.Ino)
	} else {
		for _, s.old = range slices.Backward(was) {
			if err = s.walk(ctx, "", sync.OnceValues(top), at.Ino); err != nil {
				break
			}
		}
	}
	r := &Result{Files: int(s.files.Load()), Folders: int(s.folders.Load()), Others: int(s.others.Load()), Changed: int(s.changed.Load()),
		Deleted: int(s.deleted.Load()), Same: int(s.same.Load()), Bytes: s.bytes.Load(), Whole: s.whole, Snapshot: s.new, Again: again}
	if err == nil {
		err = dst.SettleAll(ctx)
	}
	if err != nil {
		return r, err
	}
	// What is known of the folder itself comes last, with the mark.
	d, err := src.Differences(ctx, &meta.QDifferences{Bucket: s.bucket, New: s.new, Path: s.base, After: "\xff"})
	if err != nil {
		return r, err
	}
	done := mark{ID: m.ID, From: m.From, Of: []string{s.new}, Made: map[string]int64{s.new: snap.At}, Owner: o.owner()}
	if _, err := s.save(ctx, at, d.Itself.Meta, &done, s.owned(d.Itself)); err != nil {
		return r, fmt.Errorf("the destination: %w", err)
	}
	if o.Keep > 0 {
		// Not the name of the source's: a schedule here can have used the same one.
		name := s.new
		if o.Snapshot != "" {
			name = newName()
		}
		_, r.NotKept = dst.TakeSnapshot(ctx, &meta.TakeSnapshot{Bucket: s.to.Name, Name: name, Keep: int64(o.Keep)})
	}
	// Those of before aren't needed any more.
	l, err := src.Snapshots(ctx, s.bucket)
	if err != nil {
		return r, nil // the next one does it
	}
	for _, x := range l {
		if x.For == m.ID && x.Name != s.new {
			src.DeleteSnapshot(ctx, s.bucket, x.Name)
		}
	}
	return r, nil
}

// root finds or makes the folder to send to.
func (s *sender) root(ctx context.Context, p string) (*meta.Inode, error) {
	i, err := s.dst.Inode(ctx, s.to.Root)
	for name := range strings.SplitSeq(p, "/") {
		if name == "" || err != nil {
			continue
		}
		dir := i.Ino
		if i, err = s.dst.Lookup(ctx, dir, name); meta.CodeOf(err) == meta.NoEntry {
			i, err = s.dst.Make(ctx, &meta.Make{Parent: dir, Name: name, Kind: meta.Dir, Mode: 0755})
		}
		if err == nil && i.Kind != meta.Dir {
			return nil, fmt.Errorf("%s isn't a folder", name)
		}
	}
	return i, err
}

// mark reads what the folder says, or begins anew if it may.
func (s *sender) mark(ctx context.Context, at *meta.Inode, from string) (*mark, error) {
	m := &mark{}
	if x := at.Meta[markKey]; x != "" && json.Unmarshal([]byte(x), m) == nil && m.ID != "" {
		if m.From == from {
			return m, nil
		}
		if !s.o.Replace {
			return nil, fmt.Errorf("that folder has what was sent from %s. --replace makes it a copy of this one instead", shown(m.From))
		}
	} else if !s.o.Replace {
		l, err := s.dst.ReadDir(ctx, at.Ino, "", 1)
		if err != nil {
			return nil, fmt.Errorf("the destination: %w", err)
		}
		if len(l.List) > 0 {
			return nil, errors.New("the destination has something in it that wasn't sent there. --replace deletes what isn't in the source")
		}
	}
	id := make([]byte, 8)
	rand.Read(id)
	return &mark{ID: "send-" + hex.EncodeToString(id), From: from}, nil
}

func shown(p string) string {
	b, rest := split(p)
	return b + ":" + rest
}

// of returns the snapshots of a mark if all are still there.
func (s *sender) of(ctx context.Context, m *mark) ([]string, error) {
	l, err := s.src.Snapshots(ctx, s.bucket)
	if err != nil {
		return nil, fmt.Errorf("the source: %w", err)
	}
	for _, name := range m.Of {
		if !slices.ContainsFunc(l, func(x *meta.Snapshot) bool { return x.Name == name && (x.For == m.ID || x.At == m.Made[name]) }) {
			return nil, nil
		}
	}
	return m.Of, nil
}

func newName() string { return "send_" + time.Now().Format("2006-01-02_150405.000") }

// snapshot finds the one to send, or makes it.
func (s *sender) snapshot(ctx context.Context, id string) (found *meta.Snapshot, err error) {
	if s.o.Snapshot != "" {
		l, err := s.src.Snapshots(ctx, s.bucket)
		if err != nil {
			return nil, err
		}
		for _, x := range l {
			if x.Name == s.o.Snapshot {
				return x, nil
			}
			// Those kept for a next time are deleted then, maybe while this goes on.
			if s.o.Snapshot == Latest && x.For == "" && (found == nil || x.At > found.At) {
				found = x
			}
		}
		if found == nil && s.o.Snapshot == Latest {
			return nil, fmt.Errorf("the bucket %s has none", s.bucket)
		} else if found == nil {
			return nil, fmt.Errorf("the bucket %s has none with the name %s", s.bucket, s.o.Snapshot)
		}
		return found, nil
	}
	for {
		x, err := s.src.TakeSnapshot(ctx, &meta.TakeSnapshot{Bucket: s.bucket, Name: newName(), For: id})
		if meta.CodeOf(err) != meta.Exists {
			return x, err
		}
		time.Sleep(time.Millisecond)
	}
}

// save writes a mark, and with like all else of the folder.
func (s *sender) save(ctx context.Context, at *meta.Inode, has map[string]string, m *mark, like ...*meta.Inode) (*meta.Inode, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	a := meta.Attrs{}
	if len(like) > 0 {
		a = attrs(like[0])
	}
	a.Meta = maps.Clone(has)
	if a.Meta == nil {
		a.Meta = map[string]string{}
	}
	a.Meta[markKey] = string(b)
	return s.dst.SetAttr(ctx, &meta.SetAttr{Ino: at.Ino, Attrs: a})
}

func attrs(i *meta.Inode) meta.Attrs {
	a := meta.Attrs{Mode: &i.Mode, UID: &i.UID, GID: &i.GID, Mtime: &i.Mtime, Type: &i.Type, Meta: map[string]string{}}
	if i.Atime != 0 {
		a.Atime = &i.Atime
	}
	for k, v := range i.Meta {
		if k != markKey {
			a.Meta[k] = v
		}
	}
	return a
}

func (s *sender) say(what, p string) {
	if s.o.Say != nil {
		s.o.Say(what, p)
	}
}

// each does something for all of a list, several at once, until one fails.
func each[T any](ctx context.Context, l []T, slots chan struct{}, fn func(context.Context, T) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for _, x := range l {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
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

type below struct {
	d   meta.Difference
	ino uint64
}

// walk makes one folder the same, and then those in it. from finds it in the new
// snapshot, which is only done for what has to be read.
func (s *sender) walk(ctx context.Context, p string, from func() (uint64, error), at uint64) error {
	old := s.old
	var has map[string]*meta.Inode // with whole, what is there
	if s.whole {
		old, has = "", map[string]*meta.Inode{}
		for after := ""; ; {
			l, err := s.dst.ReadDir(ctx, at, after, 2000)
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			for _, i := range l.List {
				has[i.Name] = i
				after = i.EntryKey()
			}
			if !l.More {
				break
			}
		}
	}
	seen := map[string]bool{}
	for after := ""; ; {
		d, err := s.src.Differences(ctx, &meta.QDifferences{Bucket: s.bucket, Old: old, New: s.new, Path: s.base + p, After: after})
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		var gone, other []meta.Difference
		var dirs []meta.Difference
		for _, x := range d.List {
			x.New = s.owned(x.New)
			switch {
			case x.New == nil:
				gone = append(gone, x)
				continue
			case x.New.Kind == meta.Dir:
				dirs = append(dirs, x)
			default:
				other = append(other, x)
			}
			if s.whole {
				seen[x.Name] = true
			}
		}
		there := func(ctx context.Context, name string) (*meta.Inode, error) {
			if s.whole {
				return has[name], nil
			}
			i, err := s.dst.Lookup(ctx, at, name)
			if meta.CodeOf(err) == meta.NoEntry {
				return nil, nil
			}
			return i, err
		}
		if err := each(ctx, gone, s.slots, func(ctx context.Context, x meta.Difference) error {
			i, err := there(ctx, x.Name)
			// One of another kind has taken its place already.
			if err != nil || i == nil || (i.Kind == meta.Dir) != (x.Old == meta.Dir) {
				return err
			}
			return s.remove(ctx, at, i, p+x.Name)
		}); err != nil {
			return err
		}
		if err := each(ctx, other, s.slots, func(ctx context.Context, x meta.Difference) error {
			i, err := there(ctx, x.Name)
			if err == nil {
				err = s.put(ctx, x, from, at, i, p+x.Name)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", p+x.Name, err)
			}
			return nil
		}); err != nil {
			return err
		}
		var in []below
		var mu sync.Mutex
		if err := each(ctx, dirs, s.slots, func(ctx context.Context, x meta.Difference) error {
			i, err := there(ctx, x.Name)
			if err == nil && i != nil && i.Kind != meta.Dir {
				err, i = s.remove(ctx, at, i, p+x.Name), nil
			}
			if err == nil && i == nil {
				s.say("make", p+x.Name+"/")
				s.folders.Add(1)
				i, err = s.dst.Make(ctx, &meta.Make{Parent: at, Name: x.Name, Kind: meta.Dir, Mode: 0700})
			}
			if err != nil {
				return fmt.Errorf("%s: %w", p+x.Name, err)
			}
			mu.Lock()
			in = append(in, below{x, i.Ino})
			mu.Unlock()
			return nil
		}); err != nil {
			return err
		}
		if err := s.inside(ctx, p, from, in); err != nil {
			return err
		}
		if after = d.After; after == "" {
			break
		}
	}
	for name, i := range has {
		if !seen[name] {
			if err := s.remove(ctx, at, i, p+name); err != nil {
				return err
			}
		}
	}
	return nil
}

// inside goes on with folders in one, some at once if not too many others are
// being walked. When all in one is done it gets its time, which that changes.
func (s *sender) inside(ctx context.Context, p string, from func() (uint64, error), in []below) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	one := func(x below) error {
		name := p + x.d.Name
		if x.d.Within {
			err := s.walk(ctx, name+"/", sync.OnceValues(func() (uint64, error) {
				up, err := from()
				if err != nil {
					return 0, err
				}
				i, err := s.src.Lookup(ctx, up, x.d.Name)
				if err != nil {
					return 0, err
				}
				return i.Ino, nil
			}), x.ino)
			if err != nil {
				return err
			}
		}
		if _, err := s.dst.SetAttr(ctx, &meta.SetAttr{Ino: x.ino, Attrs: attrs(x.d.New)}); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
	var wg sync.WaitGroup
	for _, x := range in {
		if ctx.Err() != nil {
			break
		}
		select {
		case s.walks <- struct{}{}:
			wg.Go(func() {
				defer func() { <-s.walks }()
				if err := one(x); err != nil {
					cancel(err)
				}
			})
		default:
			if err := one(x); err != nil {
				cancel(err)
			}
		}
	}
	wg.Wait()
	return context.Cause(ctx)
}

// remove deletes what is there with a name, and all in it.
func (s *sender) remove(ctx context.Context, at uint64, i *meta.Inode, p string) error {
	if i.Kind == meta.Dir {
		for {
			l, err := s.dst.ReadDir(ctx, i.Ino, "", 1000)
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			for _, x := range l.List {
				if err := s.remove(ctx, i.Ino, x, p+"/"+x.Name); err != nil {
					return err
				}
			}
			if !l.More {
				break
			}
		}
	}
	s.say("delete", p)
	s.deleted.Add(1)
	if err := s.dst.Remove(ctx, at, i.Name, i.Kind == meta.Dir); err != nil && meta.CodeOf(err) != meta.NoEntry {
		return fmt.Errorf("%s: %w", p, err)
	}
	return nil
}

func sameAttrs(a, b *meta.Inode) bool {
	return a.Mode == b.Mode && a.UID == b.UID && a.GID == b.GID && a.Mtime == b.Mtime && a.Type == b.Type && maps.Equal(a.Meta, b.Meta)
}

// put sends what isn't a folder. i is what is there with the name, or nil.
func (s *sender) put(ctx context.Context, x meta.Difference, from func() (uint64, error), at uint64, i *meta.Inode, p string) error {
	n := x.New
	if i != nil && i.Kind != n.Kind {
		if err := s.remove(ctx, at, i, p); err != nil {
			return err
		}
		i = nil
	}
	if n.Kind != meta.File {
		if i != nil && i.Target == n.Target && i.Rdev == n.Rdev {
			if sameAttrs(i, n) {
				s.same.Add(1)
				return nil
			}
		} else {
			if i != nil {
				if err := s.remove(ctx, at, i, p); err != nil {
					return err
				}
			}
			s.say("make", p)
			var err error
			if i, err = s.dst.Make(ctx, &meta.Make{Parent: at, Name: x.Name, Kind: n.Kind, Mode: n.Mode, UID: n.UID, GID: n.GID, Target: n.Target, Rdev: n.Rdev}); err != nil {
				return err
			}
		}
		s.others.Add(1)
		_, err := s.dst.SetAttr(ctx, &meta.SetAttr{Ino: i.Ino, Attrs: attrs(n)})
		return err
	}

	all := x.All || i == nil
	if s.whole {
		all = i == nil || i.Size != n.Size || i.Mtime != n.Mtime
		if !all && sameAttrs(i, n) {
			s.same.Add(1)
			return nil
		}
	}
	if !all && !s.whole && len(x.Pieces) == 0 && i.Size != n.Size {
		all = true // cut or made longer, which is seldom
	}
	if !all && (s.whole || len(x.Pieces) == 0) {
		s.say("change", p)
		s.changed.Add(1)
		_, err := s.dst.SetAttr(ctx, &meta.SetAttr{Ino: i.Ino, Attrs: attrs(n)})
		return err
	}
	dir, err := from()
	if err != nil {
		return err
	}
	is, err := s.src.Lookup(ctx, dir, x.Name)
	if err != nil {
		return err
	}
	is = s.owned(is)
	if is.Size > bigSize {
		select {
		case s.big <- struct{}{}:
			defer func() { <-s.big }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.say("send", p)
	cs, err := s.src.FileChunk(ctx, is)
	if err != nil {
		return err
	}
	if !all && is.Size > bigSize && uint64(len(x.Pieces))*2*uint64(cs) < is.Size {
		return s.patch(ctx, x.Pieces, is, int64(cs), i.Ino)
	}
	return s.replace(ctx, x.Name, is, at, i)
}

// patch sends some pieces of a large file.
func (s *sender) patch(ctx context.Context, pieces []uint64, is *meta.Inode, cs int64, to uint64) error {
	const together = 16 << 20
	size := int64(is.Size)
	var spans []client.Span
	n := int64(0)
	write := func() error {
		if len(spans) == 0 {
			return nil
		}
		_, err := s.dst.WriteAt(ctx, to, spans, is.Mtime)
		spans, n = nil, 0
		return err
	}
	for _, idx := range pieces {
		off := int64(idx) * cs
		if off >= size {
			continue
		}
		b := make([]byte, min(cs, size-off))
		r := s.src.Reader(ctx, is, off, int64(len(b)))
		_, err := io.ReadFull(r, b)
		r.Close()
		if err != nil {
			return err
		}
		s.bytes.Add(int64(len(b)))
		spans = append(spans, client.Span{Off: off, Data: b})
		if n += int64(len(b)); n >= together {
			if err := write(); err != nil {
				return err
			}
		}
	}
	if err := write(); err != nil {
		return err
	}
	if _, err := s.dst.Truncate(ctx, to, size, is.Mtime); err != nil {
		return err
	}
	s.changed.Add(1)
	_, err := s.dst.SetAttr(ctx, &meta.SetAttr{Ino: to, Attrs: attrs(is)})
	return err
}

// replace sends a file as a whole. It is there with the name when all of it is.
func (s *sender) replace(ctx context.Context, name string, is *meta.Inode, at uint64, i *meta.Inode) error {
	r := s.src.Reader(ctx, is, 0, int64(is.Size))
	defer r.Close()
	b, err := s.dst.Build(ctx, s.to, client.Sized(r, int64(is.Size)), false)
	if err != nil {
		return err
	}
	if b.Size != int64(is.Size) {
		s.dst.Discard(b)
		return io.ErrUnexpectedEOF
	}
	put := &meta.PutObject{Bucket: s.to.Name, Path: name, Parent: at, ETag: cmp.Or(is.ETag, b.ETag()), Attrs: attrs(is), UID: is.UID, GID: is.GID}
	if i != nil {
		put.Replace = i.Ino
	}
	if _, err := s.dst.Put(ctx, put, b); err != nil {
		s.dst.Discard(b)
		return err
	}
	s.files.Add(1)
	s.bytes.Add(b.Size)
	return nil
}
