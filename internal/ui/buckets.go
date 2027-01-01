package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

type bucket struct {
	Name     string   `json:"name"`
	Copies   int      `json:"copies"`
	Rule     string   `json:"rule"`        // how many copies, and where: see meta.ParseGroups
	Writes   int      `json:"writeCopies"` // how many a write waits for
	Archive  *archive `json:"archive"`     // null if chunks stay however old they are
	Items    int64    `json:"items"`       // files, folders and links
	Bytes    int64    `json:"bytes"`
	Quota    uint64   `json:"quota"` // of bytes, 0 for none
	Posix    bool     `json:"posix"` // S3 goes by owner and mode of files
	UID      uint32   `json:"uid"`
	GID      uint32   `json:"gid"`
	FileMode string   `json:"fileMode"`
	DirMode  string   `json:"dirMode"`
	Created  int64    `json:"created"`   // Unix ms
	Chunk    uint32   `json:"chunkSize"` // 0 for the cluster's
	Open     bool     `json:"open"`      // whoever asks may see its files
	Schedule schedule `json:"schedule"`  // of its snapshots
	objects
}

// shut is for what an owner and mode keep from who asks.
var shut = &refusal{http.StatusForbidden, "You don't have permission to open this file or folder."}

var closed = &refusal{http.StatusForbidden, "Your account has no access to the files of this bucket."}

type archive struct {
	Rule  string `json:"rule"`
	After int64  `json:"after"` // seconds
}

// asked is what is given, nil for nothing and with no rule for none.
func (x *archive) asked() (*meta.Archiving, error) {
	if x == nil {
		return nil, nil
	}
	if strings.TrimSpace(x.Rule) == "" {
		return &meta.Archiving{}, nil
	}
	l, err := meta.ParseGroups(x.Rule)
	if err != nil {
		return nil, bad("Archive copies: " + err.Error())
	}
	if x.After < 0 || x.After > 1e9 {
		return nil, bad("The time after which chunks are archived is out of range.")
	}
	return &meta.Archiving{Groups: l, After: x.After * 1e9}, nil
}

func toBucket(b *meta.Bucket) bucket {
	var i *archive
	if x := b.Archive; x != nil {
		i = &archive{meta.ShowGroups(x.Groups), x.After / 1e9}
	}
	return bucket{Name: b.Name, Copies: b.Copies, Rule: b.Copying(), Archive: i, Writes: b.Writes(), Items: b.Files, Bytes: b.Bytes, Quota: b.Quota, Posix: b.Posix, UID: b.UID, GID: b.GID,
		FileMode: fmt.Sprintf("%04o", b.FileMode), DirMode: fmt.Sprintf("%04o", b.DirMode), Created: b.Created / 1e6, Chunk: b.ChunkSize, Schedule: toSchedule(b), objects: toObjects(b)}
}

func (s *server) buckets(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	l, err := s.c.Buckets(ctx)
	if err != nil {
		return err
	}
	out := []bucket{}
	for _, b := range l {
		x := toBucket(b)
		x.Open = whoAsks(r).opens(b.Name)
		out = append(out, x)
	}
	reply(w, http.StatusOK, out)
	return nil
}

func mode(s string) (uint32, error) {
	if s == "" {
		return 0, nil // the cluster's default
	}
	m, err := strconv.ParseUint(s, 8, 32)
	if err != nil || m == 0 || m > 07777 {
		return 0, bad("A mode must be an octal number from 0001 to 7777, like 0644.")
	}
	return uint32(m), nil
}

// copies checks both numbers. writes is 0 if it wasn't given.
func copies(n, writes int) error {
	if n < 1 || n > 9 {
		return bad("Copies must be from 1 to 9.")
	}
	if writes < 0 || writes > n {
		return bad("The copies before a write is confirmed must be at least 1, and no more than all copies.")
	}
	return nil
}

func (s *server) createBucket(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name     string   `json:"name"`
		Copies   *int     `json:"copies"` // as many as fit the cluster if it isn't given
		Rule     string   `json:"rule"`   // instead of copies
		Archive  *archive `json:"archive"`
		Writes   int      `json:"writeCopies"`
		UID      uint32   `json:"uid"`
		GID      uint32   `json:"gid"`
		FileMode string   `json:"fileMode"`
		DirMode  string   `json:"dirMode"`
		Chunk    uint32   `json:"chunkSize"`
		Quota    uint64   `json:"quota"`
		Posix    bool     `json:"posix"`
		askedObjects
	}
	if err := input(r, &in); err != nil {
		return err
	}
	n := 0
	if in.Copies != nil {
		n = *in.Copies
	}
	var groups []meta.Group
	if in.Rule != "" {
		var err error
		if n, groups, err = meta.ParseCopies(in.Rule); err != nil {
			return bad("Copies: " + err.Error())
		}
	}
	archiving, err := in.Archive.asked()
	if err != nil {
		return err
	}
	if in.Copies != nil || in.Rule != "" || in.Writes != 0 {
		if err := copies(n, in.Writes); err != nil {
			return err
		}
	}
	if in.Chunk != 0 && !meta.ValidChunkSize(uint64(in.Chunk)) {
		return bad("The chunk size has to be a power of 2 from 4096 to 4194304.")
	}
	if in.Writes == 0 {
		in.Writes = meta.DefaultWriteCopies
	}
	fm, err := mode(in.FileMode)
	if err != nil {
		return err
	}
	dm, err := mode(in.DirMode)
	if err != nil {
		return err
	}
	set, err := in.askedObjects.read(in.Name)
	if err != nil {
		return err
	}
	if set.Versioning != nil && *set.Versioning != meta.Versioned {
		return bad("A new bucket has no versions that could be suspended.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	b, err := s.c.CreateBucket(ctx, &meta.CreateBucket{Name: in.Name, Copies: n, Groups: groups, Archive: archiving, WriteCopies: in.Writes, UID: in.UID, GID: in.GID,
		FileMode: fm, DirMode: dm, ChunkSize: in.Chunk, Quota: in.Quota, Posix: in.Posix,
		Versioned: set.Versioning != nil, Lock: set.Lock != nil})
	if err == nil && set.Lock != nil && set.Lock.Mode != 0 {
		b, err = s.c.SetObjects(ctx, &meta.SetObjects{Bucket: in.Name, Lock: set.Lock})
	}
	if err != nil {
		return err
	}
	s.log.Info("ui: bucket created", "bucket", b.Name, "copies", b.Copying(), "write_copies", b.Writes())
	reply(w, http.StatusCreated, toBucket(b))
	return nil
}

// updateBucket changes what is given, and leaves the rest as it is.
func (s *server) updateBucket(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Copies  *int     `json:"copies"`
		Rule    string   `json:"rule"` // instead of copies
		Writes  *int     `json:"writeCopies"`
		Archive *archive `json:"archive"`
		Quota   *uint64  `json:"quota"`
		Posix   *bool    `json:"posix"`
		askedObjects
	}
	if err := input(r, &in); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	was, err := s.c.Bucket(ctx, r.PathValue("bucket"))
	if err != nil {
		return err
	}
	n, groups, writes := was.Copies, was.Groups, 0 // which leaves it as it is
	if in.Copies != nil {
		n, groups = *in.Copies, nil
	}
	if in.Rule != "" {
		if n, groups, err = meta.ParseCopies(in.Rule); err != nil {
			return bad("Copies: " + err.Error())
		}
	}
	if in.Writes != nil {
		writes = *in.Writes
	}
	archiving, err := in.Archive.asked()
	if err != nil {
		return err
	}
	if err := copies(n, writes); err != nil {
		return err
	}
	set, err := in.askedObjects.read(was.Name)
	if err != nil {
		return err
	}
	if set.Versioning != nil || set.Lock != nil { // first, as it may be refused
		if _, err := s.c.SetObjects(ctx, set); err != nil {
			return err
		}
	}
	b, err := s.c.UpdateBucket(ctx, &meta.UpdateBucket{Name: was.Name, Copies: n, Groups: groups, Archive: archiving, WriteCopies: writes, Quota: in.Quota, Posix: in.Posix})
	if err != nil {
		return err
	}
	s.log.Info("ui: bucket changed", "bucket", b.Name, "copies", b.Copying(), "write_copies", b.Writes(), "quota", b.Quota)
	reply(w, http.StatusOK, toBucket(b))
	return nil
}

func (s *server) deleteBucket(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	name := r.PathValue("bucket")
	if err := s.c.DeleteBucket(ctx, name); err != nil {
		if errors.Is(err, meta.Err(meta.NotEmpty)) {
			return &refusal{http.StatusConflict, "Only an empty bucket can be deleted. Delete its files, old versions and snapshots first."}
		}
		return err
	}
	s.log.Info("ui: bucket deleted", "bucket", name)
	reply(w, http.StatusOK, struct{}{})
	return nil
}

// ---- files
//
// A name in a folder is any bytes but "/" and NUL, which need not be text. The
// page is given each as a key, the name escaped for a query, and a path is keys
// joined by "/". The name beside it is only for showing.

type entry struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Kind   string `json:"kind"` // "file", "dir" or "link"
	Size   uint64 `json:"size"`
	Mtime  int64  `json:"mtime"` // Unix ms
	Mode   string `json:"mode"`
	UID    uint32 `json:"uid"`
	GID    uint32 `json:"gid"`
	Target string `json:"target,omitempty"`
}

type crumb struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type folder struct {
	Snapshot string  `json:"snapshot"` // the one it is in, "" if it isn't in any
	Crumbs   []crumb `json:"crumbs"`
	Entries  []entry `json:"entries"`
	// Next, when set, is what to pass as after for the rest.
	Next string `json:"next"`
}

// shown is a name with what can't be seen, or would reorder the text around it,
// written out.
func shown(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); {
		c, n := utf8.DecodeRuneInString(name[i:])
		switch {
		case c == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, name[i])
		case !unicode.IsGraphic(c):
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteRune(c)
		}
		i += n
	}
	return b.String()
}

func modeString(i *meta.Inode) string {
	b := []byte("rwxrwxrwx")
	for n := range b {
		if i.Mode&(0400>>n) == 0 {
			b[n] = '-'
		}
	}
	for _, s := range []struct {
		bit     uint32
		at      int
		on, off byte
	}{{04000, 2, 's', 'S'}, {02000, 5, 's', 'S'}, {01000, 8, 't', 'T'}} {
		if i.Mode&s.bit != 0 {
			if b[s.at] == 'x' {
				b[s.at] = s.on
			} else {
				b[s.at] = s.off
			}
		}
	}
	return string(b)
}

// holds is Bucket.For, with an error as it is told here.
func holds(b *meta.Bucket, by *meta.Who) (*meta.Who, error) {
	w, err := b.For(by)
	if err != nil {
		return nil, &refusal{http.StatusForbidden, "This bucket uses permissions by file, and your account has no user id."}
	}
	return w, nil
}

// walk finds what a path in a bucket names, "" for the bucket's root, and the
// folder it is in. Who asks has to be allowed to do with it what they need.
func (s *server) walk(ctx context.Context, by *meta.Who, need uint32, name, path string) (b *meta.Bucket, parent, at *meta.Inode, names []string, err error) {
	if b, err = s.c.Bucket(ctx, name); err != nil {
		return
	}
	if by, err = holds(b, by); err != nil {
		return
	}
	if at, err = s.c.Inode(ctx, b.Root); err != nil {
		return
	}
	if path == "" {
		if !by.May(at, need) {
			err = shut
		}
		return
	}
	names = strings.Split(path, "/")
	if len(names) > 128 {
		err = bad("The path has too many folders.")
		return
	}
	for _, n := range names {
		if !meta.ValidName(n) {
			err = notFound("There is no such file or folder.")
			return
		}
		if parent = at; !by.May(parent, meta.MayExec) {
			err = shut
			return
		}
		if at, err = s.c.Lookup(ctx, parent.Ino, n); err != nil {
			return
		}
	}
	if !by.May(at, need) {
		err = shut
	}
	return
}

func (s *server) files(w http.ResponseWriter, r *http.Request) error {
	if !whoAsks(r).opens(r.PathValue("bucket")) {
		return closed
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	q := r.URL.Query()
	_, _, at, names, err := s.walk(ctx, whoAsks(r).who(), meta.MayRead|meta.MayExec, r.PathValue("bucket"), q.Get("path"))
	if err != nil {
		return err
	}
	if at.Kind != meta.Dir {
		return bad("That isn't a folder.")
	}
	page, err := s.c.ReadDir(ctx, at.Ino, q.Get("after"), 500)
	if err != nil {
		return err
	}
	out := folder{Crumbs: []crumb{}, Entries: []entry{}}
	if at.Snap != 0 {
		if out.Snapshot = "all"; len(names) > 1 {
			out.Snapshot = shown(names[1])
		}
	}
	path := ""
	for _, n := range names {
		if path != "" {
			path += "/"
		}
		path += url.QueryEscape(n)
		out.Crumbs = append(out.Crumbs, crumb{shown(n), path})
	}
	for _, i := range page.List {
		e := entry{Key: url.QueryEscape(i.Name), Name: shown(i.Name), Kind: "file", Size: i.Size, Mtime: i.Mtime / 1e6,
			Mode: modeString(i), UID: i.UID, GID: i.GID}
		switch i.Kind {
		case meta.Dir:
			e.Kind, e.Size = "dir", 0
		case meta.Symlink:
			e.Kind, e.Target = "link", shown(i.Target)
		case meta.File:
		default:
			e.Kind = "special"
		}
		out.Entries = append(out.Entries, e)
	}
	if page.More && len(page.List) > 0 {
		out.Next = url.QueryEscape(page.List[len(page.List)-1].EntryKey())
	}
	reply(w, http.StatusOK, out)
	return nil
}

func (s *server) deleteFile(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	path := r.URL.Query().Get("path")
	b, parent, at, names, err := s.walk(ctx, nil, 0, r.PathValue("bucket"), path)
	if err != nil {
		return err
	}
	if parent == nil {
		return bad("The bucket itself can't be deleted here.")
	}
	name := names[len(names)-1]
	if at.Kind == meta.Dir {
		if err = s.c.Remove(ctx, parent.Ino, name, true); errors.Is(err, meta.Err(meta.NotEmpty)) {
			return &refusal{http.StatusConflict, "Only an empty folder can be deleted here."}
		} else if err == nil {
			reply(w, http.StatusOK, struct{}{})
		}
		return err
	}
	// By path, as S3 does, folders that were only there for this file go too.
	// Such a path has a limit that a folder made over NFS doesn't.
	if len(path) <= 1024 && len(strings.Join(names, "/")) <= 1024 {
		err = s.c.RemoveObject(ctx, &meta.RemoveObject{Bucket: b.Name, Path: strings.Join(names, "/")})
	} else {
		err = s.c.Remove(ctx, parent.Ino, name, false)
	}
	if err != nil {
		return err
	}
	s.log.Info("ui: file deleted", "bucket", b.Name, "path", strings.Join(names, "/"))
	reply(w, http.StatusOK, struct{}{})
	return nil
}

// download sends a file, always as something to save and never to show.
func (s *server) download(w http.ResponseWriter, r *http.Request) error {
	if !whoAsks(r).opens(r.PathValue("bucket")) {
		return closed
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	_, parent, at, names, err := s.walk(ctx, whoAsks(r).who(), meta.MayRead, r.PathValue("bucket"), r.URL.Query().Get("path"))
	if err != nil {
		return err
	}
	if parent == nil || at.Kind != meta.File {
		return bad("Only a file can be downloaded.")
	}
	// The whole file may take far longer than wait; it ends with the request.
	body := s.c.Reader(r.Context(), at, 0, int64(at.Size))
	defer body.Close()
	// The first part is read before anything is sent, so that a file that
	// can't be read gets an error and not an empty download.
	first := make([]byte, 32<<10)
	n, err := io.ReadFull(body, first)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}

	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", disposition(names[len(names)-1]))
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Content-Length", strconv.FormatUint(at.Size, 10))
	if r.Method == http.MethodHead {
		return nil
	}
	_, err = w.Write(first[:n])
	if err == nil {
		_, err = io.Copy(w, body)
	}
	if err != nil {
		s.log.Warn("ui: download broke off", "error", err)
		panic(http.ErrAbortHandler) // so it is seen to be incomplete
	}
	return nil
}

func disposition(name string) string {
	name = strings.Map(func(c rune) rune {
		if !unicode.IsGraphic(c) || c == '\\' {
			return '_'
		}
		return c
	}, strings.ToValidUTF8(name, "_"))
	if d := mime.FormatMediaType("attachment", map[string]string{"filename": name}); d != "" {
		return d
	}
	return "attachment"
}

// into is the folder that something is to be put in, and its name.
func (s *server) into(ctx context.Context, r *http.Request) (*meta.Bucket, *meta.Inode, string, error) {
	b, _, at, _, err := s.walk(ctx, nil, 0, r.PathValue("bucket"), r.URL.Query().Get("path"))
	name := r.URL.Query().Get("name")
	switch {
	case err != nil:
		return nil, nil, "", err
	case at.Kind != meta.Dir:
		return nil, nil, "", bad("That isn't a folder.")
	case at.Snap != 0:
		return nil, nil, "", meta.Err(meta.ReadOnly)
	case !meta.ValidName(name) || !utf8.ValidString(name):
		return nil, nil, "", bad("A name can have up to 255 bytes and no slash.")
	}
	return b, at, name, nil
}

// upload makes a file of the request's body. One that is there is only replaced
// with replace=1.
func (s *server) upload(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context() // it takes as long as it takes
	b, at, name, err := s.into(ctx, r)
	if err != nil {
		return err
	}
	req := &meta.PutObject{Bucket: b.Name, Parent: at.Ino, Path: name, Inherit: true, Keep: true, By: whoAsks(r).who()}
	switch old, err := s.c.Lookup(ctx, at.Ino, name); {
	case errors.Is(err, meta.Err(meta.NoEntry)):
	case err != nil:
		return err
	case old.Kind == meta.Dir || r.URL.Query().Get("replace") != "1":
		return &refusal{http.StatusConflict, "Something with that name already exists."}
	default:
		req.Replace = old.Ino
	}
	x, err := s.c.Build(ctx, b, client.Sized(r.Body, r.ContentLength), false)
	if err != nil {
		return err
	}
	if r.ContentLength >= 0 && x.Size != r.ContentLength {
		s.c.Discard(x)
		return bad("The upload was interrupted.")
	}
	req.ETag = x.ETag()
	if _, err := s.c.Put(ctx, req, x); err != nil {
		s.c.Discard(x)
		return err
	}
	reply(w, http.StatusCreated, struct{}{})
	return nil
}

func (s *server) makeFolder(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	b, at, name, err := s.into(ctx, r)
	if err != nil {
		return err
	}
	uid, gid, mode := at.UID, at.GID, b.DirMode
	if w, _ := b.For(whoAsks(r).who()); w != nil {
		uid, gid = w.Owner(at)
		mode |= at.Mode & 02000
	}
	if _, err := s.c.Make(ctx, &meta.Make{Parent: at.Ino, Name: name, Kind: meta.Dir, Mode: mode, UID: uid, GID: gid}); err != nil {
		if errors.Is(err, meta.Err(meta.Exists)) {
			return &refusal{http.StatusConflict, "Something with that name already exists."}
		}
		return err
	}
	reply(w, http.StatusCreated, struct{}{})
	return nil
}
