package meta

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
)

// Queries read the state. Those marked "master" are answered by the active
// master from what it knows besides, not from the state alone.
type (
	QInode  struct{ Ino uint64 } // "inode" -> Inode
	QLookup struct {             // "lookup" -> Inode; ".." is the folder above
		Parent uint64
		Name   string
	}
	QPath struct { // "path" -> Inode
		Bucket, Path string
		// By is who asks, and Need what they have to be allowed with it.
		By   *Who
		Need uint32
	}
	QReadDir struct { // "readdir" -> DirPage; After is an Inode.EntryKey
		Ino   uint64
		After string
		Max   int
	}
	DirPage struct {
		List []*Inode
		More bool
	}
	QList struct { // "list" -> Listing
		Bucket, Prefix, Delimiter, After string
		Max                              int
		By                               *Who // folders they may not read are left out
	}
	// QVersion asks for one version of an object, "" for the newest. "version" -> FoundVersion
	QVersion struct {
		Bucket, Path, ID string
		By               *Who
		Need             uint32
	}
	// QVersions lists the versions of objects: see View.Versions. "versions" -> VersionList
	QVersions struct {
		Bucket, Prefix, Delimiter, AfterPath, AfterID string
		Max                                           int
		By                                            *Who
	}
	QPieces struct { // "pieces" -> PiecesReply
		Ino, First uint64
		Count      int
		// Also are other files that are likely to be read next. Those that
		// have become large or are gone are left out of the answer.
		Also []uint64
	}
	PiecesReply struct {
		Inode     *Inode
		ChunkSize uint32
		Places    []Place
		Servers   map[string]string // address of each chunk server that is up
		Also      []FilePlaces
	}
	FilePlaces struct { // where all of a small file is
		Inode  *Inode
		Places []Place
	}
	QBucket    struct{ Name string }   // "bucket" -> Bucket
	QBuckets   struct{}                // "buckets" -> []*Bucket
	QSnapshots struct{ Bucket string } // "snapshots" -> []*Snapshot
	// QDifferences compares a folder in two snapshots: see Differences.
	QDifferences struct{ Bucket, Old, New, Path, After string } // "differences"
	QUsers       struct{}                                       // "users" -> []*User, without secrets
	QUpload      struct {                                       // "upload" -> UploadReply
		ID      string
		NoParts bool // they aren't needed
	}
	QUploads    struct{ Bucket string } // "uploads" -> []*Upload
	UploadReply struct {
		Upload *Upload
		Bucket string // its name
		Parts  []Part
	}
	QTestLock struct { // "test-lock" -> LockReply
		Ino  uint64
		Lock Lock
	}
	LockReply struct{ Lock *Lock }
	QInfo     struct{} // "info" -> Info

	// QBalance evens out the disks now, or stops that. (master) "balance" -> nothing
	QBalance struct{ On bool }
	// QAllocate asks where to put chunks. (master) "allocate" -> Allocation
	QAllocate struct {
		Bucket uint32
		Chunks []Want
		// Reserve may use the last of the room, which is kept for taking journals
		// into their files.
		Reserve bool
	}
	Want struct {
		Hash Hash
		Size uint32
		// Have are copies just uploaded for it that a receipt is held for.
		Have []Copy
		// Avoid are servers that just failed.
		Avoid []string
		// Force asks for all copies anew: what is stored turned out not to count.
		Force bool
	}
	Allocation struct {
		Ticket int64
		Items  []Placing // for each Want
		// Servers are all that take chunks now, and Copies is on how many a
		// write to the bucket has to be, for choosing places without asking for a while.
		Servers []Taker
		Copies  int
		// Demand is set if copies belong on certain disks, or share machines.
		// Then Servers has each of them once for each disk.
		Demand *Demand
		// Tight says that there soon may be no room any more. Then clients ask before
		// they take data that they can't be rid of.
		Tight bool
	}
	Taker struct {
		Address
		Machine string
		Free    uint64
		Tags    []string
	}
	// Placing: upload the chunk to all of Servers, none when enough have it.
	Placing struct{ Servers []Address }
	Address struct {
		ID, Addr string
		Disk     string // the one to store it on, "" for any
	}

	// QSigningKey asks for the key to check an S3 signature with. (master)
	// "signing-key" -> SigningKey
	QSigningKey struct{ AccessKey, Date, Region, Service string }
	SigningKey  struct {
		Key  []byte
		User User // without its secret
	}

	// QStatus asks about the cluster. (master) "status" -> Status
	QStatus struct{}
	Status  struct {
		Masters []MasterStatus
		Servers []ServerStatus
		Repair  RepairStatus
		Info    Info
		Members []MemberStatus // everybody gossip knows
		Work    Work
		Locked  int // files with locks, counted up to MaxLocked
		Balance BalanceStatus
		Stuck   []Stuck
		// Level is what the cluster's could be, with this master, and Behind who
		// has to get that version first. Guests are clients with another version
		// than this master, which work as they are.
		Level  int
		Behind []string
		// ClusterKeys are the ids of those that the active master has, and
		// KeyChange is set while the cluster key is being changed.
		ClusterKeys []string   `msgpack:",omitempty"`
		KeyChange   *KeyChange `msgpack:",omitempty"`
		Guests      []string
		// Alerts are what is wrong, and AlertsAt when the active master looked last,
		// Unix ns: 0 when it only just became active.
		Alerts   []Alert `msgpack:",omitempty"`
		AlertsAt int64   `msgpack:",omitempty"`
		Space    Space
	}
	// Space is what is wrong as disks are full, in words. Each is empty when
	// nothing is.
	Space struct {
		Full    string   // why nothing can be written
		Waits   string   // why copies can't be made or moved
		Filling []string // disks that are full or soon will be
	}
	// BalanceStatus is about chunks moving between disks.
	BalanceStatus struct {
		Off    bool // evening out is switched off
		Asked  bool // it goes on because it was asked for
		Moving bool
		Left   uint64 // bytes, about; 0 while it isn't known if any chunk can move
		Moved  uint64 // chunks, since this master became active
		Drains []Drain
		// Ended is when the last one that was asked for ended by itself, Unix ns; 0 if
		// none did since this master became active. It moved Ends chunks, and with Stuck
		// the disks still differ, but no chunk can be moved that would help.
		Ended int64  `msgpack:",omitempty"`
		Ends  uint64 `msgpack:",omitempty"`
		Stuck bool   `msgpack:",omitempty"`
	}
	// Drain is a server, or one disk of it, being emptied. It can be taken away
	// when Known and Left is 0.
	Drain struct {
		Server, Disk string // Disk is its folder, "" for the whole server
		Left         uint64 // chunks with a copy still there
		Known        bool   // Left was counted
		// Copied says that all of a whole server's chunks have enough copies
		// elsewhere, so that those here only have to be deleted.
		Copied bool
	}
	// Work is what the active master did since it was started.
	Work struct {
		Instance         string // another one each time the process starts
		Uptime           int64  // ns, by its own clock
		Queries, Changes uint64 // requests answered
	}
	// Traffic is what a chunk server did since it was started. Copies are
	// chunks it fetched from others; those aren't in what the others read.
	Traffic struct {
		Instance              string
		Uptime                int64
		Read, Written, Copied uint64 // bytes
		Reads, Writes, Copies uint64
		Now                   Rates
	}
	// Rates is how much of it there was a second lately.
	Rates struct {
		Read, Written, Copied float64 // bytes
		Reads, Writes, Copies float64
	}
	MasterStatus struct {
		ID, Addr, Mode   string
		Epoch            uint64
		LastIndex        uint64
		Applied          uint64
		Reachable        bool
		SecondsSinceSeen float64
		// Version it runs, and how much its clock is ahead of the active master's, in
		// ns. Not known: "" and 0.
		Version string `msgpack:",omitempty"`
		ClockBy int64  `msgpack:",omitempty"`
		Disk    int    // how much room it has: 0 for enough, 1 for little, 2 for none
		Second  string `msgpack:",omitempty"` // its address on the storage network
	}
	ServerStatus struct {
		Server
		Up        bool
		DownFor   float64 // seconds
		DiskStats []DiskStatus
		Second    string // its address on the storage network
		Traffic   Traffic
		// As for a master.
		Version string `msgpack:",omitempty"`
		ClockBy int64  `msgpack:",omitempty"`
	}
	DiskStatus struct {
		ID, Path, Error           string
		Total, Free, Used, Chunks uint64
		Up                        bool
		// Reads and Writes are how often a second its files of chunks and journals
		// were read and written lately, for clients, copies and tidying.
		Reads, Writes float64
	}
	RepairStatus struct {
		Scanned   uint64 // chunks looked at in the last full round
		LastRound int64  // when it ended, Unix ns
		Under     uint64 // chunks with too few copies on servers that are up
		Leaving   uint64 // enough, but only with those on servers that are being emptied
		Over      uint64
		Lost      uint64 // chunks in use with no copy recorded
		Unused    uint64
		// UnusedNext is when the first unused one will be deleted, Unix ns, 0 for none.
		UnusedNext int64 `msgpack:",omitempty"`
		// Misplaced have copies elsewhere than their buckets ask for, Sharing
		// several on one machine as there are too few, and Archived weren't written for
		// long. Placed counts moves to where copies belong.
		Misplaced, Sharing, Archived, Placed uint64
		Waiting                              uint64 // chunks just written that get their other copies now
		Repairing                            int
		CopiesMade                           uint64 // since this master became active
		CopiesCut                            uint64
		LostExamples                         []string
		// Unknown are chunks from before the cluster was rescued from a copy of
		// its metadata, which that doesn't have.
		Unknown, UnknownBytes uint64
		// Damaged copies were found since this master became active.
		Damaged uint64 `msgpack:",omitempty"`
	}
	MemberStatus struct {
		ID, Role, Addr, State string
		// InGossip is one that has the cluster key, and Keys are the ids of those
		// it has.
		InGossip bool     `msgpack:",omitempty"`
		Keys     []string `msgpack:",omitempty"`
	}
	// KeyChange is how far the change to another cluster key is.
	KeyChange struct {
		New, Old string   // ids
		Without  []string // who has the cluster key, and not the new one
		Parts    []string // keys that would no longer be good without the old one
		Secrets  int      // of S3 users, encrypted with the old one
		Level    bool     // all have the version that this needs
	}

	// NewUser is the command "user-new", which the active master turns into
	// "user-put" by encrypting the secret. With none, the user keeps its own.
	NewUser struct {
		User   User
		Secret string
		// Password is for the web UI, and is kept as a hash. The same goes for none.
		Password string
		// APIToken is the hash of a new token for the API. With none the user keeps
		// the one they have.
		APIToken []byte `msgpack:",omitempty"`
		// Was is the user's password until now. With it only Password counts, and
		// of User the key: somebody changes their own.
		Was string `msgpack:",omitempty"`
	}
	// QLogin is the query "login" -> *User, who has this name and password and may
	// use the web UI. The active master answers it itself.
	QLogin struct{ Name, Password string }
)

// Query is a read, answered by the active master.
type Query struct {
	Name string `msgpack:"n"`
	Body []byte `msgpack:"b"`
	// Watcher is who asks, if it is one. Under a lease the master needn't make
	// sure that it is still active: nobody else can have changed anything.
	Watcher uint64 `msgpack:"w,omitempty"`
	Leased  bool   `msgpack:"l,omitempty"`
	// Session is the asker's, which can read a file that it has the journal of.
	// Taking is that journal for the active master itself, once it is sealed.
	Session uint64    `msgpack:"s,omitempty"`
	Taking  JournalID `msgpack:"j,omitempty"`
}

// Answer is what a query gives, and the entry up to which the state was read.
type Answer struct {
	Index uint64 `msgpack:"i,omitempty"`
	Err   *Error `msgpack:"e,omitempty"`
	Body  []byte `msgpack:"b,omitempty"`
}

// Watch asks for changes and for the lease to go on: see package watch.
type (
	Watch struct {
		ID    uint64 `msgpack:"i"` // 0 to begin
		Ack   uint64 `msgpack:"a"` // changes up to this one are dealt with
		Leave bool   `msgpack:"l,omitempty"`
		// Release gives holds back, and Quick says that nothing else is wanted.
		Release []uint64 `msgpack:"r,omitempty"`
		Quick   bool     `msgpack:"q,omitempty"`
		// Holds are what a new one had at the master before.
		Holds []Held `msgpack:"h,omitempty"`
		// Session is the asker's, to be told when others want locks that it keeps.
		Session uint64 `msgpack:"s,omitempty"`
		// By is the key it was asked with, set by the active master.
		By string `msgpack:"-"`
	}
	Held struct {
		Dir uint64 `msgpack:"d"`
		Tag uint64 `msgpack:"t"`
	}
	Watched struct {
		ID      uint64    `msgpack:"i"`
		Granted bool      `msgpack:"g"` // the lease goes on, from when this was asked
		Touched []Touched `msgpack:"t"`
		Recall  []uint64  `msgpack:"r,omitempty"` // holds to give back
		Held    []uint64  `msgpack:"h,omitempty"` // of Holds, those it still has
		Locks   []uint64  `msgpack:"k,omitempty"` // files whose locks others want: see GiveLocks
		// ReadOnly are the buckets that the watcher's key may only read. The master
		// refuses a change all the same: this is for saying so before data is taken.
		ReadOnly []uint32 `msgpack:"ro,omitempty"`
	}
)

// What a key in Change and Touched is about.
type KeyKind int

const (
	KeyBucket  KeyKind = iota
	KeyInode           // ino
	KeyEntry           // ino of the folder, and the name
	KeyHeld            // ino of a folder: all that is in it
	KeyLock            // ino of a file whose locks a session kept that has ended
	KeyJournal         // ino of a file whose journal was sealed
)

// watched says whether gateways may have what is at a key in memory.
func watched(k string) bool { return k[0] == kInode || k[0] == kEntry || k[0] == kBucket }

// InodeKey and EntryKey are such keys. An entry's says whether it is a folder.
func InodeKey(ino uint64) string { return string(key(kInode, be8(ino))) }

func EntryKey(parent uint64, name string, dir bool) string {
	return string(entryKey(parent, name, dir))
}

func HeldKey(dir uint64) string { return string(key(kHeld, be8(dir))) }

// ParseKey takes apart a key of Change or Touched.
func ParseKey(k []byte) (kind KeyKind, ino uint64, name string) {
	switch k[0] {
	case kInode:
		return KeyInode, be8u(k[1:]), ""
	case kHeld:
		return KeyHeld, be8u(k[1:]), ""
	case kLock:
		return KeyLock, be8u(k[1:]), ""
	case kJournal:
		return KeyJournal, be8u(k[1:]), ""
	case kEntry:
		return KeyEntry, be8u(k[1:]), strings.TrimSuffix(string(k[9:]), "/")
	}
	return KeyBucket, 0, ""
}

// EntryIno is the value of an entry's key.
func EntryIno(v []byte) uint64 { return be8u(v) }

// MaxAlso is how many other files' content can be asked for with one's.
const MaxAlso = 16

var queries = map[string]func(v *View, body []byte) (any, error){
	"inode":  query(func(v *View, q *QInode) (any, error) { return v.Inode(q.Ino) }),
	"lookup": query(func(v *View, q *QLookup) (any, error) { return v.Lookup(q.Parent, q.Name) }),
	"path":   query(func(v *View, q *QPath) (any, error) { return v.path(q) }),
	"readdir": query(func(v *View, q *QReadDir) (any, error) {
		l, more, err := v.ReadDir(q.Ino, q.After, min(max(q.Max, 1), 2000))
		return &DirPage{l, more}, err
	}),
	"list": query(func(v *View, q *QList) (any, error) {
		return v.list(q.Bucket, q.Prefix, q.Delimiter, q.After, min(q.Max, 1000), q.By)
	}),
	"policy":    query(func(v *View, q *QPolicy) (any, error) { return v.Policy(q.Bucket) }),
	"lifecycle": query(func(v *View, q *QLifecycle) (any, error) { return v.Lifecycle(q.Bucket) }),
	"version":   query(func(v *View, q *QVersion) (any, error) { return v.Version(q) }),
	"versions": query(func(v *View, q *QVersions) (any, error) {
		q.Max = min(q.Max, 1000)
		return v.Versions(q)
	}),
	"pieces": query(func(v *View, q *QPieces) (any, error) {
		i, places, err := v.Pieces(q.Ino, q.First, min(max(q.Count, 1), MaxPieces))
		if err != nil {
			return nil, err
		}
		r := &PiecesReply{Inode: i, ChunkSize: v.t.chunkSize(i), Places: places, Servers: v.t.addressesOf()}
		for _, ino := range q.Also[:min(len(q.Also), MaxAlso)] {
			if _, ok := v.t.journal(ino); ok {
				continue
			}
			i, places, err := v.Pieces(ino, 0, 1)
			if err == nil && i.Parent == r.Inode.Parent && i.Size <= uint64(r.ChunkSize) {
				r.Also = append(r.Also, FilePlaces{i, places})
			}
		}
		return r, nil
	}),
	"bucket":  query(func(v *View, q *QBucket) (any, error) { return v.Bucket(q.Name) }),
	"buckets": query(func(v *View, q *QBuckets) (any, error) { return v.Buckets(), nil }),
	"snapshots": query(func(v *View, q *QSnapshots) (any, error) {
		b, err := v.Bucket(q.Bucket)
		if err != nil {
			return nil, err
		}
		return v.SnapshotsOf(b.ID), nil
	}),
	"differences": query(func(v *View, q *QDifferences) (any, error) { return v.Differences(q) }),
	"users": query(func(v *View, q *QUsers) (any, error) {
		l := v.Users()
		for _, u := range l {
			u.Hide()
			if k := v.t.tokenOf(u.Key); k != nil && k.User == u.Key {
				if u.Token = TokenMount; k.controls() {
					u.Token = TokenControl
				}
			}
		}
		return l, nil
	}),
	"keys": query(func(v *View, q *QKeys) (any, error) { return v.Keys(), nil }),
	"upload": query(func(v *View, q *QUpload) (any, error) {
		u, parts, err := v.Upload(q.ID, !q.NoParts)
		if err != nil {
			return nil, err
		}
		b, ok := v.BucketByID(u.Bucket)
		if !ok {
			return nil, errf(NoBucket, "of upload %s", q.ID)
		}
		return &UploadReply{Upload: u, Bucket: b.Name, Parts: parts}, nil
	}),
	"uploads": query(func(v *View, q *QUploads) (any, error) {
		b, err := v.Bucket(q.Bucket)
		if err != nil {
			return nil, err
		}
		return v.Uploads(b.ID), nil
	}),
	"test-lock": query(func(v *View, q *QTestLock) (any, error) { return &LockReply{v.TestLock(q.Ino, &q.Lock)}, nil }),
	"info":      query(func(v *View, q *QInfo) (any, error) { return v.Info(), nil }),
}

func query[Q any](fn func(*View, *Q) (any, error)) func(*View, []byte) (any, error) {
	return func(v *View, body []byte) (any, error) {
		var q Q
		if err := unmarshal(body, &q); err != nil {
			return nil, errf(Invalid, "query: %v", err)
		}
		return fn(v, &q)
	}
}

// RunQuery answers a query from the state, or returns nil for one that isn't
// answered from it.
func (s *State) RunQuery(name string, body []byte) (*Answer, error) {
	return s.ReadQuery(&Query{Name: name, Body: body}, nil, nil)
}

// ReadQuery is RunQuery for somebody, and tells saw, if it isn't nil, which folders
// it looked at. The answer to one about pieces is given to pieces, if that isn't
// nil, before it is encoded.
func (s *State) ReadQuery(q *Query, saw func(dir uint64), pieces func(*PiecesReply) error) (*Answer, error) {
	fn, known := queries[q.Name]
	if !known {
		return nil, nil
	}
	a := &Answer{}
	var r *PiecesReply
	err := s.View(func(v *View) error {
		v.t.saw, v.t.asker = saw, &asker{q.Session, q.Taking}
		if q.Taking != (JournalID{}) {
			v.t.saw = nil // see Reads
		}
		at, err := readApplied(v.t.b)
		if err != nil {
			return err
		}
		a.Index = at.Index
		x, err := fn(v, q.Body)
		if err != nil {
			return err
		}
		if p, ok := x.(*PiecesReply); ok && pieces != nil {
			r = p // nothing in it is the store's or anybody else's
			return nil
		}
		a.Body = Encode(x)
		return nil
	})
	if err == nil && r != nil {
		if err := pieces(r); err != nil {
			return nil, err
		}
		a.Body = Encode(r)
	}
	var e *Error
	if errors.As(err, &e) && e.Code != Internal {
		a.Err, err = e, nil
	}
	return a, err
}

// Reads tells which folders a command would look at, or into, if it was
// carried out now.
//
// It tells of none when the master takes a journal in. That changes what is in a
// file, and no names, and who holds the folder hears of it like all others. It
// mustn't be waited for: it may itself be waiting for a change that this is in the
// way of.
func (s *State) Reads(c *Command, saw func(dir uint64)) error {
	return s.View(func(v *View) error {
		var dirs []uint64
		v.t.dirty, v.t.saw = map[string][]byte{}, func(dir uint64) { dirs = append(dirs, dir) }
		defer func() {
			for _, dir := range dirs {
				if !v.t.taking {
					saw(dir)
				}
			}
		}()
		if r := v.t.run(c); r.Err != nil && (r.Err.Code == Unfilled || r.Err.Code == Journaled) {
			return r.Err // it can't be told yet
		}
		return nil
	})
}

// MaxLocked is how many files with locks a status counts.
const MaxLocked = 10000

// Single says in words what there is only one of, so that losing one machine
// loses data. It is no error: a cluster may begin like that.
func (s *Status) Single() (l []string) {
	if len(s.Masters) == 1 {
		l = append(l, "there is only one master. If its disk is lost, all file names are lost, and with them the files.")
	}
	machines := map[string]bool{}
	for _, x := range s.Servers {
		machines[x.Machine] = true
	}
	if len(machines) == 1 {
		l = append(l, "all chunk servers are on one machine, so there is only one copy of each chunk.")
	}
	return l
}

// OneHost says in words which chunk servers count as different machines although
// they have the same address: a server's machine is what its configuration says,
// and else its own name. Copies on them would then be lost together. Addresses
// that are only this machine's own are for trying things, and everybody knows.
func OneHost(l []*Server) (out []string) {
	by := map[string][]*Server{}
	var hosts []string
	for _, x := range l {
		h, _, err := net.SplitHostPort(x.Addr)
		if err != nil || h == "localhost" || net.ParseIP(h).IsLoopback() {
			continue
		}
		if by[h] == nil {
			hosts = append(hosts, h)
		}
		by[h] = append(by[h], x)
	}
	for _, h := range hosts {
		var names []string
		machines := map[string]bool{}
		for _, x := range by[h] {
			names = append(names, x.ID)
			slices.Sort(names)
			machines[x.Machine] = true
		}
		if len(machines) > 1 {
			out = append(out, fmt.Sprintf("the chunk servers %s have the same address, %s, and count as %d machines. Copies on them are lost together. Set the same machine in [chunks] of each.",
				strings.Join(names, ", "), h, len(machines)))
		}
	}
	return out
}

// Done says whether the old cluster key can go.
func (c *KeyChange) Done() bool {
	return c.Level && len(c.Without) == 0 && len(c.Parts) == 0 && c.Secrets == 0
}

// Left says what has to be done before that, in lines.
func (c *KeyChange) Left() (l []string) {
	if !c.Level {
		l = append(l, "not all masters and chunk servers have the version for this yet")
	}
	if len(c.Without) > 0 {
		l = append(l, "without the new key: "+strings.Join(c.Without, ", ")+". Give each the new cluster key file and restart it")
	}
	if c.Secrets > 0 && len(c.Without) == 0 {
		l = append(l, fmt.Sprintf("%d S3 secrets are still to be encrypted with the new key, which happens automatically", c.Secrets))
	}
	if len(c.Parts) > 0 {
		l = append(l, "would be shut out: "+strings.Join(c.Parts, ", ")+". Each takes the new key by itself when it runs. If one doesn't run, run \"sennit key renew\" with its configuration, or make it a new one")
	}
	return l
}

// OneHost is that for all chunk servers.
func (s *Status) OneHost() []string {
	var l []*Server
	for i := range s.Servers {
		l = append(l, &s.Servers[i].Server)
	}
	out := OneHost(l)
	// Masters on one machine are lost together too, and with them the majority.
	by := map[string][]string{}
	var hosts []string
	for _, m := range s.Masters {
		h, _, err := net.SplitHostPort(m.Addr)
		if err != nil || h == "localhost" || net.ParseIP(h).IsLoopback() {
			continue
		}
		if by[h] == nil {
			hosts = append(hosts, h)
		}
		by[h] = append(by[h], m.ID)
	}
	for _, h := range hosts {
		if l := by[h]; len(l) > 1 {
			out = append(out, fmt.Sprintf("the masters %s have the same address, %s. If they are on one machine and it is lost, all of them are", strings.Join(l, ", "), h))
		}
	}
	return out
}
