package ui

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/tree"
)

// slow is for what may take longer than a question, and less than the page waits.
const slow = 35 * time.Second

type snapRule struct {
	Every int64 `json:"every"` // seconds
	Keep  int64 `json:"keep"`
	Lock  bool  `json:"lock"` // nobody can delete one before
}

type schedule struct {
	Folder string     `json:"folder"`
	Rules  []snapRule `json:"rules"`
}

func toSchedule(b *meta.Bucket) schedule {
	out := schedule{b.SnapshotFolder(), []snapRule{}}
	for _, r := range b.SnapRules() {
		out.Rules = append(out.Rules, snapRule{r.Every / 1e9, r.Keep / 1e9, r.Lock})
	}
	slices.SortFunc(out.Rules, func(a, b snapRule) int { return int(a.Every - b.Every) })
	return out
}

type snapshot struct {
	Name   string `json:"name"`
	Path   string `json:"path"`   // of its files, as in folder
	At     int64  `json:"at"`     // Unix ms
	Until  int64  `json:"until"`  // 0 if it isn't deleted by itself
	Locked int64  `json:"locked"` // nobody can delete it before, 0 if it isn't
	Send   bool   `json:"send"`   // kept for the next time it is sent somewhere
	Items  int64  `json:"items"`
	Bytes  int64  `json:"bytes"`
}

func toSnapshot(b *meta.Bucket, x *meta.Snapshot) snapshot {
	return snapshot{Name: x.Name, Path: url.QueryEscape(b.SnapshotFolder()) + "/" + url.QueryEscape(x.Name), At: x.At / 1e6, Until: x.Until / 1e6, Locked: x.Locked / 1e6,
		Send: strings.HasPrefix(x.For, "send-"), Items: x.Files, Bytes: x.Bytes}
}

func (s *server) snapshots(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("bucket")
	if !whoAsks(r).opens(name) {
		return closed
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	b, err := s.c.Bucket(ctx, name)
	if err != nil {
		return err
	}
	l, err := s.c.Snapshots(ctx, name)
	if err != nil {
		return err
	}
	out := struct {
		Schedule  schedule   `json:"schedule"`
		Snapshots []snapshot `json:"snapshots"` // the newest first
	}{toSchedule(b), []snapshot{}}
	for _, x := range slices.Backward(l) {
		out.Snapshots = append(out.Snapshots, toSnapshot(b, x))
	}
	reply(w, http.StatusOK, out)
	return nil
}

func (s *server) takeSnapshot(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name string `json:"name"` // the time if it isn't given
		Keep int64  `json:"keep"` // seconds, 0 until it is deleted
		Lock bool   `json:"lock"`
	}
	if err := input(r, &in); err != nil {
		return err
	}
	if in.Keep < 0 || in.Keep > 100*365*86400 {
		return bad("The time to keep it is out of range.")
	}
	if in.Name = strings.TrimSpace(in.Name); in.Name == "" {
		in.Name = time.Now().Format("2006-01-02_150405")
	}
	ctx, cancel := context.WithTimeout(r.Context(), slow)
	defer cancel()
	x, err := s.c.TakeSnapshot(ctx, &meta.TakeSnapshot{Bucket: r.PathValue("bucket"), Name: in.Name, Keep: in.Keep * 1e9, Lock: in.Lock})
	if err != nil {
		return err
	}
	b, err := s.c.Bucket(ctx, r.PathValue("bucket"))
	if err != nil {
		return err
	}
	reply(w, http.StatusCreated, toSnapshot(b, x))
	return nil
}

func (s *server) deleteSnapshot(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	if err := s.c.DeleteSnapshot(ctx, r.PathValue("bucket"), r.PathValue("name")); err != nil {
		return err
	}
	reply(w, http.StatusOK, struct{}{})
	return nil
}

func (s *server) setSchedule(w http.ResponseWriter, r *http.Request) error {
	var in schedule
	if err := input(r, &in); err != nil {
		return err
	}
	rules := []meta.SnapRule{}
	for _, x := range in.Rules {
		if x.Every <= 0 || x.Keep <= 0 || max(x.Every, x.Keep) > 100*365*86400 {
			return bad("How often and how long have to be more than nothing, and less than 100 years.")
		}
		rules = append(rules, meta.SnapRule{Every: x.Every * 1e9, Keep: x.Keep * 1e9, Lock: x.Lock})
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	b, err := s.c.SetSnapshots(ctx, &meta.SetSnapshots{Bucket: r.PathValue("bucket"), Folder: in.Folder, Rules: &rules})
	if err != nil {
		return err
	}
	reply(w, http.StatusOK, toSchedule(b))
	return nil
}

// restore copies a folder or a file, of a snapshot or not, to a name in the same
// bucket that is free. No content is copied.
func (s *server) restore(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		From string `json:"from"` // a path as in folder
		To   string `json:"to"`   // as it is written
	}
	if err := input(r, &in); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), slow)
	defer cancel()
	from, err := url.QueryUnescape(in.From)
	if err != nil {
		return bad("The path can't be read.")
	}
	to := strings.Split(strings.Trim(in.To, "/"), "/")
	for _, n := range to {
		if !meta.ValidName(n) {
			return bad("Give a name or a path in the bucket, like site-restored.")
		}
	}
	name := r.PathValue("bucket")
	_, _, src, names, err := s.walk(ctx, nil, 0, name, from)
	if err != nil {
		return err
	}
	last := to[len(to)-1]
	switch _, _, _, _, err := s.walk(ctx, nil, 0, name, strings.Join(to, "/")); {
	case err == nil:
		return &refusal{http.StatusConflict, "There is something with that name already. Choose another."}
	case !errors.Is(err, meta.Err(meta.NoEntry)):
		return err
	}
	if src.Kind == meta.Dir {
		_, err = tree.Copy(ctx, s.c, strings.Join(append([]string{name}, names...), "/"), name+"/"+strings.Join(to, "/"), tree.Options{})
	} else {
		var into *meta.Inode
		if _, _, into, _, err = s.walk(ctx, nil, 0, name, strings.Join(to[:len(to)-1], "/")); err != nil {
			if errors.Is(err, meta.Err(meta.NoEntry)) {
				return notFound("There is no such folder to put it in.")
			}
			return err
		}
		err = tree.File(ctx, s.c, src, into, last)
	}
	if err != nil {
		return err
	}
	reply(w, http.StatusOK, struct{}{})
	return nil
}
