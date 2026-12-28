package meta

import "github.com/vmihailenco/msgpack/v5"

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
	}
	QPieces struct { // "pieces" -> PiecesReply
		Ino, First uint64
		Count      int
	}
	PiecesReply struct {
		Inode     *Inode
		ChunkSize uint32
		Places    []Place
		Servers   map[string]string // address of each chunk server that is up
	}
	QBucket     struct{ Name string }   // "bucket" -> Bucket
	QBuckets    struct{}                // "buckets" -> []*Bucket
	QUsers      struct{}                // "users" -> []*User, without secrets
	QUpload     struct{ ID string }     // "upload" -> UploadReply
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

	// QAllocate asks where to put chunks. (master) "allocate" -> Allocation
	QAllocate struct {
		Bucket uint32
		Chunks []Want
	}
	Want struct {
		Hash Hash
		Size uint32
		// Have are copies just uploaded for it that a receipt is held for.
		Have []string
		// Avoid are servers that just failed.
		Avoid []string
		// Force asks for all copies anew: what is stored turned out not to count.
		Force bool
	}
	Allocation struct {
		Ticket int64
		Items  []Placing // for each Want
	}
	// Placing: upload the chunk to all of Servers, none when enough have it.
	Placing struct{ Servers []Address }
	Address struct{ ID, Addr string }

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
	}
	MasterStatus struct {
		ID, Addr, Mode   string
		Epoch            uint64
		LastIndex        uint64
		Applied          uint64
		Reachable        bool
		SecondsSinceSeen float64
	}
	ServerStatus struct {
		Server
		Up        bool
		DownFor   float64 // seconds
		DiskStats []DiskStatus
	}
	DiskStatus struct {
		ID, Path, Error           string
		Total, Free, Used, Chunks uint64
		Up                        bool
	}
	RepairStatus struct {
		Scanned      uint64 // chunks looked at in the last full round
		LastRound    int64  // when it ended, Unix ns
		Under        uint64 // chunks with too few copies on servers that are up
		Over         uint64
		Lost         uint64 // chunks in use with no copy recorded
		Unused       uint64
		Repairing    int
		CopiesMade   uint64 // since this master became active
		CopiesCut    uint64
		LostExamples []string
	}
	MemberStatus struct{ ID, Role, Addr, State string }

	// NewUser is the command "user-new", which the active master turns into
	// "user-put" by encrypting the secret. With none, the user keeps its own.
	NewUser struct {
		User   User
		Secret string
	}
)

var queries = map[string]func(v *View, body []byte) (any, error){
	"inode":  query(func(v *View, q *QInode) (any, error) { return v.Inode(q.Ino) }),
	"lookup": query(func(v *View, q *QLookup) (any, error) { return v.Lookup(q.Parent, q.Name) }),
	"path":   query(func(v *View, q *QPath) (any, error) { return v.Path(q.Bucket, q.Path) }),
	"readdir": query(func(v *View, q *QReadDir) (any, error) {
		l, more, err := v.ReadDir(q.Ino, q.After, min(max(q.Max, 1), 2000))
		return &DirPage{l, more}, err
	}),
	"list": query(func(v *View, q *QList) (any, error) {
		return v.List(q.Bucket, q.Prefix, q.Delimiter, q.After, min(q.Max, 1000))
	}),
	"pieces": query(func(v *View, q *QPieces) (any, error) {
		i, places, err := v.Pieces(q.Ino, q.First, min(max(q.Count, 1), MaxPieces))
		if err != nil {
			return nil, err
		}
		r := &PiecesReply{Inode: i, ChunkSize: v.Info().ChunkSize, Places: places, Servers: map[string]string{}}
		for _, s := range v.Servers() {
			r.Servers[s.ID] = s.Addr
		}
		return r, nil
	}),
	"bucket":  query(func(v *View, q *QBucket) (any, error) { return v.Bucket(q.Name) }),
	"buckets": query(func(v *View, q *QBuckets) (any, error) { return v.Buckets(), nil }),
	"users": query(func(v *View, q *QUsers) (any, error) {
		l := v.Users()
		for _, u := range l {
			u.Secret = nil
		}
		return l, nil
	}),
	"upload": query(func(v *View, q *QUpload) (any, error) {
		u, parts, err := v.Upload(q.ID)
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
		if err := msgpack.Unmarshal(body, &q); err != nil {
			return nil, errf(Invalid, "query: %v", err)
		}
		return fn(v, &q)
	}
}

// RunQuery answers a query from the state. known is false for one that isn't
// answered from it.
func (s *State) RunQuery(name string, body []byte) (reply []byte, known bool, err error) {
	fn, known := queries[name]
	if !known {
		return nil, false, nil
	}
	err = s.View(func(v *View) error {
		x, err := fn(v, body)
		if err != nil {
			return err
		}
		reply = Encode(x)
		return nil
	})
	return reply, true, err
}
