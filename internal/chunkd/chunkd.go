// Package chunkd is the chunk server: it stores chunks on this machine's disks
// and does what the active master asks.
package chunkd

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/sennitfs/internal/chunkstore"
	"github.com/paularlott/sennitfs/internal/journal"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/version"
	"github.com/paularlott/sennitfs/internal/wire"
)

type Config struct {
	Name       string // this chunk server's
	Machine    string // copies are kept on different ones
	Addr       string // where others reach it
	Second     string // where other chunk servers do, on a network of their own
	State      string // folder for the little it keeps besides chunks
	Disks      []string
	Limits     []uint64      // for each of Disks, or none: see chunkstore.Options
	FlushEvery time.Duration // see chunkstore.Options
	MinFree    uint64
	CacheBytes int64 // memory for the index of chunks, for each disk (128 MiB)
	SumsBytes  int64 // memory for checksums of blocks, for each disk (64 MiB)
	Remote     *wire.Remote
	Logger     *slog.Logger
	// NewDisks accepts an empty folder where a disk with chunks was before.
	NewDisks bool

	// Scrub is the bytes a second read, at most, to look for damage, on each
	// disk (20 MB/s, negative for none).
	Scrub int64
	// ScrubEvery is how long to wait after having read everything (7 days).
	ScrubEvery time.Duration
	HelloEvery time.Duration // (2s)
}

type disk struct {
	path  string
	limit uint64
	mu    sync.RWMutex
	st    chunkstore.Store // nil when it can't be used
	// journals is there when st is.
	journals *journal.Store
	id       string
	err      error
	bad      atomic.Int32  // failures in a row
	kick     chan struct{} // asks for space to be given back now
	meter    meter
}

type Server struct {
	cfg      Config
	log      *slog.Logger
	instance string
	disks    []*disk
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	busy atomic.Int64 // requests from clients being served
	// heard is when an active master answered last, Unix ns.
	heard atomic.Int64

	known *known // about keys

	started                                         time.Time
	read, reads, written, writes, copied, copiesHad atomic.Uint64

	meter meter

	fencing sync.Mutex // who writes down a new epoch

	mu    sync.Mutex
	epoch uint64
	// draining are the disks that the master says are to get nothing new.
	draining []string
	// without has the addresses on the second network that failed, and until
	// when to do without them.
	without map[string]time.Time
}

const secondAgain = 30 * time.Second

func New(cfg Config) (*Server, error) {
	if cfg.Scrub == 0 {
		cfg.Scrub = 20e6
	}
	if cfg.ScrubEvery <= 0 {
		cfg.ScrubEvery = 7 * 24 * time.Hour
	}
	if cfg.HelloEvery <= 0 {
		cfg.HelloEvery = 2 * time.Second
	}
	if len(cfg.Disks) == 0 {
		return nil, errors.New("a chunk server needs at least one disk")
	}
	s := &Server{cfg: cfg, log: cfg.Logger, instance: rand.Text(), started: time.Now(), without: map[string]time.Time{}}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if err := os.MkdirAll(cfg.State, 0700); err != nil {
		return nil, err
	}
	var err error
	if s.known, err = openKnown(cfg.State); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(s.epochFile()); err == nil {
		s.epoch, err = strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.epochFile(), err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var wg sync.WaitGroup
	for n, p := range cfg.Disks {
		d := &disk{path: p, kick: make(chan struct{}, 1)}
		if n < len(cfg.Limits) {
			d.limit = cfg.Limits[n]
		}
		s.disks = append(s.disks, d)
		wg.Go(func() { s.open(d) })
	}
	wg.Wait()
	seen := map[string]string{}
	for _, d := range s.disks {
		if d.st == nil {
			continue
		}
		if o, ok := seen[d.id]; ok {
			s.Close()
			return nil, fmt.Errorf("%s and %s are the same disk, or one is a copy of the other", o, d.path)
		}
		seen[d.id] = d.path
	}
	return s, nil
}

// open opens a disk. One that fails doesn't keep the others from being used.
func (s *Server) open(d *disk) {
	was, err := s.knownDisk(d.path)
	if err == nil && was != "" && !s.cfg.NewDisks {
		// An empty folder is most likely a disk that isn't mounted. Starting
		// anew there would fill the disk below it.
		if ok, e := chunkstore.Exists(d.path); e != nil {
			err = e
		} else if !ok {
			err = errors.New("there were chunks here before and now there is nothing: is the disk mounted? If it was replaced, start once with --accept-new-disks")
		}
	}
	if err != nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.err == nil || d.err.Error() != err.Error() {
			s.log.Error("a disk can't be used", "disk", d.path, "error", err)
		}
		d.id, d.err = was, err
		return
	}
	var journals *journal.Store
	st, err := chunkstore.Open(d.path, chunkstore.Options{Others: func() int64 { return journals.Size() }, FlushEvery: s.cfg.FlushEvery, Logger: s.log, MinFree: s.cfg.MinFree, Limit: d.limit, CacheBytes: s.cfg.CacheBytes, SumsBytes: s.cfg.SumsBytes})
	if err == nil {
		if journals, err = journal.Open(journalsIn(d.path), s.cfg.FlushEvery); err != nil {
			st.Close()
		} else {
			journals.Room = st.Room
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.journals = journals
	if d.st, d.err = st, err; err != nil {
		s.log.Error("a disk can't be used", "disk", d.path, "error", err)
		d.st, d.id = nil, was
		return
	}
	d.id = st.ID()
	if d.id != was {
		if err := os.WriteFile(s.diskFile(d.path), []byte(d.id), 0600); err != nil {
			s.log.Warn("remembering a disk", "disk", d.path, "error", err)
		}
	}
}

// diskFile remembers which disk was at a path.
func (s *Server) diskFile(path string) string {
	h := chunkstore.Sum([]byte(path))
	return filepath.Join(s.cfg.State, "disk-"+h.String()[:16])
}

func (s *Server) knownDisk(path string) (id string, err error) {
	b, err := os.ReadFile(s.diskFile(path))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(b)), err
}

func (s *Server) Start() {
	s.wg.Go(s.hello)
	s.wg.Go(s.oldJournals)
	for _, d := range s.disks {
		s.wg.Go(func() { s.watch(d) })
		if s.cfg.Scrub > 0 {
			s.wg.Go(func() { s.scrub(d) })
		}
		s.wg.Go(func() { s.reclaim(d) })
	}
}

func (s *Server) Close() {
	s.cancel()
	s.wg.Wait()
	for _, d := range s.disks {
		d.mu.Lock()
		if d.st != nil {
			d.journals.Close()
			d.st.Close()
			d.st = nil
		}
		d.mu.Unlock()
	}
}

func (s *Server) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// yield lets requests from clients go first, but not for ever.
func (s *Server) yield() {
	for n := 0; s.busy.Load() > 0 && n < 20; n++ {
		if !s.sleep(5 * time.Millisecond) {
			return
		}
	}
}

func (s *Server) epochFile() string { return filepath.Join(s.cfg.State, "epoch") }

// fence refuses orders from a master older than one heard before, and remembers
// a newer one on disk.
func (s *Server) fence(epoch uint64) error {
	known := func() (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if epoch < s.epoch {
			return true, &meta.Error{Code: meta.Denied, Text: fmt.Sprintf("epoch %d is over, this is %d", epoch, s.epoch)}
		}
		return epoch == s.epoch, nil
	}
	if ok, err := known(); ok {
		return err
	}
	s.fencing.Lock() // and not mu: if that disk hangs, chunks can be stored all the same
	defer s.fencing.Unlock()
	if ok, err := known(); ok { // somebody else did it
		return err
	}
	tmp := s.epochFile() + ".new"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	fmt.Fprintln(f, epoch)
	if err = errors.Join(f.Sync(), f.Close()); err == nil {
		if err = os.Rename(tmp, s.epochFile()); err == nil {
			err = meta.SyncDir(s.cfg.State)
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.epoch = epoch
	s.mu.Unlock()
	return nil
}

// use calls fn with the store of a disk that can be used.
func (d *disk) use(fn func(chunkstore.Store) error) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.st == nil {
		return errNoDisk
	}
	err := fn(d.st)
	switch {
	case err == nil:
		d.bad.Store(0)
	case errors.Is(err, chunkstore.ErrNotFound), errors.Is(err, chunkstore.ErrCorrupt), errors.Is(err, chunkstore.ErrFull),
		errors.Is(err, chunkstore.ErrMismatch), errors.Is(err, chunkstore.ErrTooLarge), errors.Is(err, chunkstore.ErrRange),
		errors.Is(err, chunkstore.ErrStuck): // closing it would hang as well
	default:
		d.bad.Add(1)
	}
	return err
}

// soon has the space of deleted chunks given back now, and not within a minute.
func (d *disk) soon() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// low is the free space below which that is done after deleting.
const low = 256 << 20

var errNoDisk = errors.New("the disk can't be used")

// watch stops using a disk that keeps failing, and tries it again later.
func (s *Server) watch(d *disk) {
	for s.sleep(5 * time.Second) {
		if d.bad.Load() >= 5 {
			d.mu.Lock()
			if d.st != nil {
				s.log.Error("a disk keeps failing and is no longer used", "disk", d.path)
				d.journals.Close()
				d.st.Close()
				d.st, d.err = nil, errors.New("it kept failing")
			}
			d.bad.Store(0)
			d.mu.Unlock()
			if !s.sleep(time.Minute) {
				return
			}
		}
		d.mu.RLock()
		closed := d.st == nil
		d.mu.RUnlock()
		if closed && s.sleep(10*time.Second) {
			s.open(d)
		}
	}
}

func (s *Server) disk(id string) *disk {
	for _, d := range s.disks {
		d.mu.RLock()
		ok := d.id == id
		d.mu.RUnlock()
		if ok {
			return d
		}
	}
	return nil
}

// status describes the disks, and lists those whose id is known.
func (s *Server) status() (list []meta.DiskStatus, disks []meta.Disk) {
	for _, d := range s.disks {
		st := meta.DiskStatus{Path: d.path}
		d.mu.RLock()
		st.ID = d.id
		if d.st == nil {
			st.Error = fmt.Sprint(d.err)
		} else if d.st.Stuck() {
			st.Error = "it doesn't answer"
		} else if u, err := d.st.Usage(); err != nil {
			st.Error = err.Error()
		} else {
			st.Total, st.Free, st.Used, st.Chunks, st.Up = u.Total, u.Free, u.Used, uint64(u.Chunks), true
			if errors.Is(d.st.Room(chunkstore.MaxSize), chunkstore.ErrFull) {
				// What only compacting would give back is of no use before that is
				// done, and the master has to know that chunks are refused.
				st.Free = 0
				d.soon()
			}
			r := d.meter.add(time.Now(), u.Reads, u.Writes+d.journals.Writes())
			st.Reads, st.Writes = r[0], r[1]
		}
		d.mu.RUnlock()
		list = append(list, st)
		if st.ID != "" {
			disks = append(disks, meta.Disk{ID: st.ID, Path: d.path})
		}
	}
	return list, disks
}

func (s *Server) traffic() meta.Traffic {
	t := meta.Traffic{Instance: s.instance, Uptime: int64(time.Since(s.started)), Read: s.read.Load(), Reads: s.reads.Load(),
		Written: s.written.Load(), Writes: s.writes.Load(), Copied: s.copied.Load(), Copies: s.copiesHad.Load()}
	r := s.meter.add(time.Now(), t.Read, t.Written, t.Copied, t.Reads, t.Writes, t.Copies)
	t.Now = meta.Rates{Read: r[0], Written: r[1], Copied: r[2], Reads: r[3], Writes: r[4], Copies: r[5]}
	return t
}

// hello keeps the active master told that this server is here.
func (s *Server) hello() {
	for {
		h := &wire.Hello{Instance: s.instance, Server: meta.Server{ID: s.cfg.Name, Machine: s.cfg.Machine, Addr: s.cfg.Addr}, Second: s.cfg.Second, Traffic: s.traffic(), KeysSum: s.known.sum()}
		h.Disks, h.Server.Disks = s.status()
		h.Version, h.Clock = version.Version, time.Now().UnixNano()
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
		var w wire.Welcome
		sent := time.Now()
		err := s.cfg.Remote.Ask(ctx, "/master/hello", h, &w)
		cancel()
		wait := s.cfg.HelloEvery
		if err != nil {
			s.cfg.Remote.Elsewhere()
			wait = 200 * time.Millisecond
		} else if err := s.fence(w.Epoch); err != nil {
			if meta.CodeOf(err) != meta.Denied {
				s.log.Error("saving the epoch", "error", err)
			}
		} else {
			s.heard.Store(sent.UnixNano())
			s.mu.Lock()
			s.draining = w.Draining
			s.mu.Unlock()
			if err := s.known.told(&w, sent); err != nil {
				s.log.Error("saving which keys are good", "error", err)
			}
		}
		select {
		case <-time.After(wait):
		case <-s.known.soon:
			// Not more often than this, whoever asks.
			if !s.sleep(100 * time.Millisecond) {
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Server) full() error {
	return &meta.Error{Code: meta.Full, Text: "the disks of chunk server " + s.cfg.Name + " are full"}
}

// put stores a chunk on the disk named, or else on one of the disks. Which one follows from the chunk's
// hash, so storing it again finds the same disk, with a chance in proportion to
// the space left on each. One being drained is used only if no other can be.
func (s *Server) put(h meta.Hash, data []byte, packed bool, to string) (cp meta.Copy, err error) {
	type choice struct {
		d        *disk
		score    float64
		draining bool
	}
	s.mu.Lock()
	draining := s.draining
	s.mu.Unlock()
	var l []choice
	stuck := false
	for _, d := range s.disks {
		d.use(func(st chunkstore.Store) error {
			if st.Stuck() {
				stuck = true
				return nil
			}
			u, err := st.Usage()
			if err == nil && (to == "" || to == st.ID()) {
				l = append(l, choice{d, score(h, st.ID(), u.Free), slices.Contains(draining, st.ID())})
			}
			return err
		})
	}
	slices.SortFunc(l, func(a, b choice) int {
		if a.draining != b.draining {
			if a.draining {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.score, a.score)
	})
	if err = errNoDisk; stuck {
		err = chunkstore.ErrStuck
	}
	defer func() {
		if errors.Is(err, chunkstore.ErrFull) {
			err = s.full()
		}
	}()
	for _, c := range l {
		if err = c.d.use(func(st chunkstore.Store) error {
			put := st.Put
			if packed {
				put = st.PutPacked
			}
			stamp, err := put(h, data)
			cp = meta.Copy{Server: s.cfg.Name, Disk: st.ID(), Stamp: stamp}
			return err
		}); err == nil {
			return cp, nil
		}
		if errors.Is(err, chunkstore.ErrMismatch) {
			break
		}
		if errors.Is(err, chunkstore.ErrFull) {
			c.d.soon()
		}
	}
	return meta.Copy{}, err
}

// score is for choosing the disk with the highest one (weighted rendezvous
// hashing).
func score(h meta.Hash, disk string, free uint64) float64 {
	sum := chunkstore.Sum(append(h[:], disk...))
	u := (float64(binary.BigEndian.Uint64(sum[:])>>11) + 0.5) / (1 << 53) // in (0, 1)
	return float64(free) / -math.Log(u)
}

// get returns a chunk as it is stored, which can be compressed, and the disk it
// is on.
func (s *Server) get(h meta.Hash) (b []byte, packed bool, err error) {
	err = s.find(func(st chunkstore.Store) (e error) { b, packed, e = st.GetPacked(h); return e })
	return b, packed, err
}

// find reads a chunk by fn from the disk it is on.
func (s *Server) find(fn func(chunkstore.Store) error) error {
	err := chunkstore.ErrNotFound
	for _, d := range s.disks {
		e := d.use(fn)
		if e == nil {
			return nil
		}
		if !errors.Is(e, chunkstore.ErrNotFound) {
			err = e
		}
	}
	return err
}

// Register adds this server's requests to mux.
func (s *Server) Register(mux *http.ServeMux) {
	put := func(packed bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s.busy.Add(1)
			defer s.busy.Add(-1)
			h, err := chunkstore.ParseHash(r.PathValue("hash"))
			if err != nil {
				wire.Fail(w, err)
				return
			}
			b, err := wire.ReadBody(w, r, chunkstore.MaxSize)
			if err != nil {
				wire.Fail(w, err)
				return
			}
			size := len(b)
			if packed {
				if size, err = chunkstore.UnpackedLen(b); err != nil {
					wire.Fail(w, err)
					return
				}
			}
			then, err := wire.Then(r)
			if err != nil {
				wire.Fail(w, err)
				return
			}
			var next wire.Passed
			passed := make(chan struct{})
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			go func() {
				defer close(passed)
				if len(then) > 0 {
					var err error
					if next.Receipts, err = s.cfg.Remote.PassOn(ctx, then, h, b, packed); err != nil {
						next.Why = err.Error()
					}
				}
			}()
			cp, err := s.put(h, b, packed, r.URL.Query().Get("disk"))
			if err != nil {
				cancel()
			}
			<-passed // b is in use until then
			if err != nil {
				wire.Fail(w, err)
				return
			}
			s.written.Add(uint64(len(b)))
			s.writes.Add(1)
			rc := &meta.Receipt{Hash: h, Copy: cp, Size: uint32(size)}
			s.known.prove(rc)
			if len(then) > 0 {
				next.Receipts = append([]meta.Receipt{*rc}, next.Receipts...)
				wire.Answer(w, meta.Encode(&next))
				return
			}
			wire.Answer(w, meta.Encode(rc))
		}
	}
	mux.HandleFunc("PUT /chunk/{hash}", put(false))
	mux.HandleFunc("PUT /chunk/{hash}/packed", put(true))
	mux.HandleFunc("PUT /passed/{hash}", put(false))
	mux.HandleFunc("PUT /passed/{hash}/packed", put(true))
	mux.HandleFunc("GET /chunk/{hash}", func(w http.ResponseWriter, r *http.Request) {
		s.busy.Add(1)
		defer s.busy.Add(-1)
		h, err := chunkstore.ParseHash(r.PathValue("hash"))
		if err != nil {
			wire.Fail(w, err)
			return
		}
		b, packed, err := s.get(h)
		if err != nil {
			wire.Fail(w, err)
			return
		}
		if r.Header.Get(wire.Copying) == "" {
			s.read.Add(uint64(len(b)))
			s.reads.Add(1)
		}
		wire.AnswerChunk(w, b, packed)
	})
	mux.HandleFunc("GET /chunk/{hash}/part/{off}/{n}", func(w http.ResponseWriter, r *http.Request) {
		s.busy.Add(1)
		defer s.busy.Add(-1)
		h, err := chunkstore.ParseHash(r.PathValue("hash"))
		off, err1 := strconv.ParseUint(r.PathValue("off"), 10, 31)
		n, err2 := strconv.ParseUint(r.PathValue("n"), 10, 31)
		if err = errors.Join(err, err1, err2); err != nil {
			wire.Fail(w, err)
			return
		}
		var p *chunkstore.Part
		err = s.find(func(st chunkstore.Store) (e error) { p, e = st.GetPart(h, int(off), int(n)); return e })
		if err != nil {
			wire.Fail(w, err)
			return
		}
		s.read.Add(uint64(len(p.Data)))
		s.reads.Add(1)
		wire.AnswerPart(w, p)
	})
	s.registerCopies(mux)
	s.registerJournals(mux)
	wire.Handle(mux, "/chunks/list", func(_ context.Context, r *wire.ListChunks) (any, error) {
		d := s.disk(r.Disk)
		if d == nil {
			return nil, errNoDisk
		}
		l := &wire.ChunkList{}
		err := d.use(func(st chunkstore.Store) (err error) { l.Items, err = st.List(r.After, min(r.Max, 5000)); return err })
		return l, err
	})
	wire.Handle(mux, "/chunks/verify", func(_ context.Context, r *wire.Verify) (any, error) {
		v := &wire.Verified{}
		if r.Sync {
			done := map[string]bool{}
			for _, i := range r.Items {
				if done[i.Copy.Disk] {
					continue
				}
				done[i.Copy.Disk] = true
				if d := s.disk(i.Copy.Disk); d == nil {
					return nil, errNoDisk
				} else if err := d.use(chunkstore.Store.Sync); err != nil {
					return nil, err
				}
			}
			v.Synced = true
		}
		v.States = make([]wire.CopyState, len(r.Items))
		slots := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for n, i := range r.Items {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				v.States[n] = s.verify(i, r.Look)
			})
		}
		wg.Wait()
		if r.Prove {
			v.Receipts = make([]meta.Receipt, len(r.Items))
			for n, i := range r.Items {
				if v.States[n] == wire.Good {
					v.Receipts[n] = meta.Receipt{Hash: i.Hash, Copy: i.Copy}
					s.known.prove(&v.Receipts[n])
				}
			}
		}
		return v, nil
	})
	wire.Handle(mux, "/chunks/delete", func(_ context.Context, r *wire.DeleteChunks) (any, error) {
		if err := s.fence(r.Epoch); err != nil {
			return nil, err
		}
		v := &wire.Verified{States: make([]wire.CopyState, len(r.Items))}
		slots := make(chan struct{}, 32) // a disk puts those that come at once in one batch
		var wg sync.WaitGroup
		for n, i := range r.Items {
			if n%cap(slots) == 0 {
				s.yield()
			}
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				v.States[n] = wire.Unsure
				if d := s.disk(i.Copy.Disk); d != nil && i.Copy.Server == s.cfg.Name {
					if err := d.use(func(st chunkstore.Store) error { return st.Delete(i.Hash, i.Copy.Stamp) }); err == nil {
						v.States[n] = wire.Missing
					} else {
						s.log.Warn("deleting a chunk", "chunk", i.Hash, "error", err)
					}
				}
			})
		}
		wg.Wait()
		for _, d := range s.disks {
			d.use(func(st chunkstore.Store) error {
				if st.Room(low) != nil {
					d.soon()
				}
				return nil
			})
		}
		return v, nil
	})
	wire.Handle(mux, "/chunks/pull", func(ctx context.Context, r *wire.Pull) (any, error) {
		if err := s.fence(r.Epoch); err != nil {
			return nil, err
		}
		if !r.Soon {
			s.yield()
		}
		err := errors.New("nowhere to fetch it from")
		for _, from := range r.From {
			var b []byte
			var packed bool
			if from.ID == s.cfg.Name {
				// From one of its disks to another.
				b, packed, err = s.get(r.Hash)
			} else {
				b, packed, err = s.fetch(ctx, r.Hash, from, r.Second[from.ID])
			}
			if err != nil {
				continue
			}
			cp, err := s.put(r.Hash, b, packed, r.Disk)
			if err != nil {
				return nil, err
			}
			s.copied.Add(uint64(len(b)))
			s.copiesHad.Add(1)
			rc := &meta.Receipt{Hash: r.Hash, Copy: cp}
			s.known.prove(rc)
			return rc, nil
		}
		return nil, fmt.Errorf("fetching %s: %w", r.Hash, err)
	})
}

// fetch gets a chunk from another chunk server, over the second network if both
// are on it and it works. It is as the other one has it, perhaps compressed.
func (s *Server) fetch(ctx context.Context, h meta.Hash, from meta.Address, second string) ([]byte, bool, error) {
	get := func(call *wire.Caller, addr string) ([]byte, bool, error) {
		data, packed, err := wire.FetchChunk(ctx, call, addr, h)
		if packed != nil {
			return packed, true, err
		}
		return data, false, err
	}
	call := s.cfg.Remote.Caller.With(wire.Copying, "1")
	if second != "" && s.cfg.Second != "" {
		s.mu.Lock()
		skip := time.Now().Before(s.without[second])
		s.mu.Unlock()
		if !skip {
			b, packed, err := get(call, second)
			if err == nil {
				return b, packed, nil
			}
			if !wire.Answered(err) && !errors.Is(err, chunkstore.ErrCorrupt) && ctx.Err() == nil {
				s.mu.Lock()
				first := !time.Now().Before(s.without[second])
				s.without[second] = time.Now().Add(secondAgain)
				s.mu.Unlock()
				if first {
					s.log.Warn("the second network doesn't work, using the first", "to", from.ID, "addr", second, "error", err)
				}
			}
		}
	}
	return get(call, from.Addr)
}

func (s *Server) verify(i wire.Item, look bool) wire.CopyState {
	d := s.disk(i.Copy.Disk)
	if d == nil || i.Copy.Server != s.cfg.Name {
		return wire.Unsure
	}
	state := wire.Unsure
	d.use(func(st chunkstore.Store) error {
		ok, err := st.Has(i.Hash, i.Copy.Stamp)
		if err != nil {
			return err
		}
		if !ok {
			state = wire.Missing
			return nil
		}
		if look {
			state = wire.Good
			return nil
		}
		s.yield()
		switch _, err = st.Get(i.Hash); {
		case err == nil:
			state = wire.Good
		case errors.Is(err, chunkstore.ErrCorrupt):
			state = wire.Corrupt
		case errors.Is(err, chunkstore.ErrNotFound):
			state = wire.Missing
		}
		return err
	})
	return state
}

const (
	scrubNap  = 50 * time.Millisecond // to sleep for each small chunk costs more than reading it
	scrubNote = time.Minute
)

// scrubMark is a disk's mark. Disks can have the same name in different folders.
func scrubMark(state, path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(state, "scrubbed-"+filepath.Base(path)+"-"+hex.EncodeToString(sum[:4]))
}

// scrubFrom is the last chunk read, if not all were.
func scrubFrom(mark string) (after meta.Hash, going bool) {
	b, err := os.ReadFile(mark)
	if err != nil || len(b) != 2*len(after) {
		return after, false
	}
	if _, err := hex.Decode(after[:], b); err != nil {
		return meta.Hash{}, false
	}
	return after, true
}

// scrub reads everything on a disk, slowly, and reports what is damaged. Its mark
// is empty since the time all was read, or has the last chunk that was: after a
// restart it goes on there.
func (s *Server) scrub(d *disk) {
	mark := scrubMark(s.cfg.State, d.path)
	after, going := scrubFrom(mark)
	if fi, err := os.Stat(mark); err == nil && !going {
		if !s.sleep(max(time.Until(fi.ModTime().Add(s.cfg.ScrubEvery)), 0)) {
			return
		}
	}
	for s.sleep(time.Second) {
		n, bad, begun := 0, 0, time.Now()
		noted, owed := time.Now(), time.Duration(0)
		for {
			var l []chunkstore.Info
			err := d.use(func(st chunkstore.Store) (err error) { l, err = st.List(after, 500); return err })
			if err != nil {
				if !s.sleep(30 * time.Second) {
					return
				}
				continue
			}
			if len(l) == 0 {
				break
			}
			for k, i := range l {
				after = i.Hash
				if k > 0 && l[k-1].Hash == i.Hash {
					continue // the same content
				}
				if owed += time.Duration(float64(i.Size) / float64(s.cfg.Scrub) * 1e9); owed >= scrubNap {
					if !s.sleep(owed) {
						return
					}
					owed = 0
				}
				s.yield()
				n++
				err := d.use(func(st chunkstore.Store) error { _, err := st.Get(i.Hash); return err })
				if !errors.Is(err, chunkstore.ErrCorrupt) {
					continue
				}
				bad++
				s.log.Warn("a stored chunk is damaged", "chunk", i.Hash, "disk", d.path)
				for _, x := range l {
					if x.Hash == i.Hash {
						s.cfg.Remote.ReportBad(i.Hash, meta.Copy{Server: s.cfg.Name, Disk: d.id, Stamp: x.Stamp})
					}
				}
			}
			if time.Since(noted) >= scrubNote {
				noted = time.Now()
				os.WriteFile(mark, []byte(hex.EncodeToString(after[:])), 0600)
			}
		}
		if n > 0 {
			s.log.Info("read every chunk", "disk", d.path, "chunks", n, "damaged", bad, "took", time.Since(begun).Round(time.Second))
		}
		after = meta.Hash{}
		os.WriteFile(mark, nil, 0600)
		if !s.sleep(s.cfg.ScrubEvery) {
			return
		}
	}
}

// reclaim gives the space of deleted chunks back, now and then.
func (s *Server) reclaim(d *disk) {
	for {
		t := time.NewTimer(time.Minute)
		select {
		case <-t.C:
		case <-d.kick:
			// More is deleted right after, most likely.
			if !s.sleep(time.Second) {
				return
			}
		case <-s.ctx.Done():
			return
		}
		t.Stop()
		s.yield()
		if err := d.use(func(st chunkstore.Store) error { return st.Reclaim(s.ctx) }); err != nil && s.ctx.Err() == nil {
			s.log.Warn("reclaiming space", "disk", d.path, "error", err)
		}
	}
}
