package master

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/paularlott/sennitfs/internal/logstore"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/wire"
)

// A copy of the metadata is one file: a line that says so, the length of what
// follows and a CopyInfo, the state as State.Snapshot writes it, compressed, and
// at the end an HMAC of it all by a key made from the cluster key. So one that is
// cut short, damaged or of another cluster is noticed.
//
// It isn't encrypted: it says no more than a master's disk does, where only the
// secrets of S3 users are.
const copyMagic = "sennit-copy-1\n"

// CopyInfo is what a copy says of itself.
type CopyInfo struct {
	Version string // of SennitFS
	Master  string // it is from
	At      int64  // when it was made, Unix ns
	Unused  int64  // how long unused chunks were kept, ns
	Files   int64  // about
	Bytes   int64
}

func copyMAC(key wire.ClusterKey) hash.Hash { return hmac.New(sha256.New, key.Derive("master copy")) }

// WriteCopy writes a copy of the state as it is now. Changes go on meanwhile.
func WriteCopy(w io.Writer, keys wire.Ring, master string, s *meta.State) error {
	info := CopyInfo{Version: version.Version, Master: master, At: time.Now().UnixNano()}
	if err := s.View(func(v *meta.View) error {
		info.Unused = v.Timing().Unused
		for _, b := range v.Buckets() {
			info.Files, info.Bytes = info.Files+b.Files, info.Bytes+b.Bytes
		}
		return nil
	}); err != nil {
		return err
	}
	mac := copyMAC(keys[0])
	mw := io.MultiWriter(w, mac)
	head := meta.Encode(&info)
	if _, err := mw.Write(append(binary.BigEndian.AppendUint32([]byte(copyMagic), uint32(len(head))), head...)); err != nil {
		return err
	}
	z, err := zstd.NewWriter(mw, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	if err := errors.Join(s.Snapshot(z), z.Close()); err != nil {
		return err
	}
	_, err = w.Write(mac.Sum(nil))
	return err
}

// ReadCopyInfo reads the beginning of a copy, without checking the rest.
func ReadCopyInfo(r io.Reader) (*CopyInfo, error) {
	head := make([]byte, len(copyMagic)+4)
	if _, err := io.ReadFull(r, head); err != nil || string(head[:len(copyMagic)]) != copyMagic {
		return nil, errors.New("this isn't a copy of SennitFS's metadata")
	}
	n := binary.BigEndian.Uint32(head[len(copyMagic):])
	if n > 1<<16 {
		return nil, errors.New("the copy is damaged")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	i := &CopyInfo{}
	return i, meta.Decode(b, i)
}

// CheckCopy reads all of a copy and returns what it says of itself, if it is
// whole and was made with one of these cluster keys.
func CheckCopy(f *os.File, keys wire.Ring) (*CopyInfo, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	info, err := ReadCopyInfo(bufio.NewReader(f))
	if err != nil {
		return nil, err
	}
	var macs []hash.Hash
	var all []io.Writer
	for _, k := range keys {
		mac := copyMAC(k)
		macs, all = append(macs, mac), append(all, mac)
	}
	size := fi.Size() - sha256.Size
	if _, err := io.Copy(io.MultiWriter(all...), io.NewSectionReader(f, 0, max(size, 0))); err != nil {
		return nil, err
	}
	sum := make([]byte, sha256.Size)
	if _, err := f.ReadAt(sum, max(size, 0)); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(macs, func(m hash.Hash) bool { return hmac.Equal(sum, m.Sum(nil)) }) {
		return nil, errors.New("the copy is damaged or incomplete, or of a cluster with another key")
	}
	return info, nil
}

// HasData says whether a master was ever started with a directory.
func HasData(dir string) (bool, error) {
	l, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return len(l) > 0, err
}

// Rescue makes the data of the only master from a copy, in a directory that
// isn't there or is empty. It is there whole or not at all.
//
// id and addr are the master's. The copy has the masters there were, but which
// of them come back, and where, is for those to say who start it again.
func Rescue(dir, id, addr string, f *os.File, keys wire.Ring, log *slog.Logger) error {
	if has, err := HasData(dir); err != nil || has {
		return errors.Join(err, fmt.Errorf("there is data of a master in %s", dir))
	}
	info, err := CheckCopy(f, keys)
	if err != nil {
		return err
	}
	if err := version.Reads(info.Version); err != nil {
		return fmt.Errorf("the copy: %w", err)
	}
	tmp := dir + ".rescue"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0700); err != nil {
		return err
	}
	at, hard, err := restoreCopy(filepath.Join(tmp, "state"), id, addr, f, info, log)
	if err != nil {
		return err
	}
	if err := newLog(filepath.Join(tmp, "log"), at, hard, log); err != nil {
		return err
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	return meta.SyncDir(filepath.Dir(dir))
}

// newLog begins a log after a position.
func newLog(dir string, at mlog.Position, hard mlog.HardState, log *slog.Logger) error {
	store, err := logstore.Open(dir, logstore.Options{Logger: log})
	if err != nil {
		return err
	}
	err = store.SaveHard(hard)
	if err == nil {
		err = store.Reset(at)
	}
	return errors.Join(err, store.Close())
}

func restoreCopy(dir, id, addr string, f *os.File, info *CopyInfo, log *slog.Logger) (at mlog.Position, hard mlog.HardState, err error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return at, hard, err
	}
	r := bufio.NewReaderSize(f, 1<<20)
	if _, err := ReadCopyInfo(r); err != nil {
		return at, hard, err
	}
	z, err := zstd.NewReader(r)
	if err != nil {
		return at, hard, err
	}
	defer z.Close()
	s, err := meta.Open(dir, 0, log)
	if err != nil {
		return at, hard, err
	}
	if err = s.Restore(z); err == nil {
		at, hard, err = s.Rescue(time.Now().UnixNano(), info.At, id, addr)
	}
	return at, hard, errors.Join(err, s.Close())
}

// serveCopy answers with a copy, which has the log up to "after".
func (m *Master) serveCopy(w http.ResponseWriter, r *http.Request) {
	begun := time.Now()
	after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
	for m.state.Applied().Index < after {
		if time.Since(begun) > 10*time.Second || !sleep(r.Context(), 10*time.Millisecond) {
			wire.Fail(w, &meta.Error{Code: meta.Unavailable, Text: "this master is behind the active one"})
			return
		}
	}
	if err := WriteCopy(patient{w, http.NewResponseController(w)}, m.cfg.Keys, m.cfg.ID, m.state); err != nil {
		m.log.Warn("sending a copy of the metadata", "error", err)
		panic(http.ErrAbortHandler) // so that it doesn't look complete
	}
	m.log.Info("sent a copy of the metadata", "took", time.Since(begun).Round(time.Millisecond))
}

// patient gives up on a receiver that takes nothing for a minute: while a copy is
// read the state can't be replaced.
type patient struct {
	w  io.Writer
	rc *http.ResponseController
}

func (p patient) Write(b []byte) (int, error) {
	p.rc.SetWriteDeadline(time.Now().Add(time.Minute))
	return p.w.Write(b)
}

// damaged says which files can't be read now for want of a chunk.
func (t *term) damaged(q *wire.QDamaged) (*wire.Damaged, error) {
	p, err := t.places()
	if err != nil {
		return nil, err
	}
	r := &wire.Damaged{}
	for _, s := range p.servers {
		if s.where != up {
			r.Down = append(r.Down, s.ID)
		} else if !s.checked {
			r.Unchecked = append(r.Unchecked, s.ID)
		}
	}
	if err := t.view(func(v *meta.View) error {
		r.Paths, r.Files = v.Damaged(func(c meta.Copy) bool { at, _ := p.of(c); return at == up }, q.Max)
		r.Rescued, r.CopyAt = v.Info().Rescued, v.Info().CopyAt
		return nil
	}); err != nil {
		return nil, err
	}
	t.statMu.Lock()
	r.Unknown, r.UnknownBytes = t.stat.Unknown, t.stat.UnknownBytes
	t.statMu.Unlock()
	if r.Rescued > 0 {
		r.KeptUntil = r.Rescued + int64(t.m.cfg.Timing.RescueWait)
	}
	return r, nil
}
