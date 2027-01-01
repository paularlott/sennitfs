package meta

import (
	"slices"
)

// Who may ask what of the active master. Every command and query is in one of
// the two tables below, with the roles that may ask for it, and how the buckets
// are found that it is about. One that isn't there is refused.
//
// A key that is limited is held to its buckets here, before anything is added to
// the log. That is safe although the state may change in between: a file never
// changes its bucket, and no number of a file is used twice.

// Asker is who sent a request.
type Asker struct {
	// Cluster is for who holds the cluster key. It may ask for anything.
	Cluster bool
	Key     *Key // else

	// Proved checks a receipt: that the chunk server it names gave it, and not so
	// long ago that the copy may be gone by now.
	Proved func(*Receipt) bool
}

// ID is the key's, "" for the cluster key.
func (a *Asker) ID() string {
	if a.Key == nil {
		return ""
	}
	return a.Key.ID
}

// Limited says whether it is held to some buckets.
func (a *Asker) Limited() bool { return !a.Cluster && (a.Key == nil || a.Key.Limited) }

// scope is what is looked at to hold a key to its buckets.
type scope struct {
	*Asker
	v    *View
	sess *Session // of a command
}

type access struct {
	may []string
	// limited returns an error unless all that the request is about is in the
	// key's buckets. Without it, a limited key may not ask at all.
	limited func(s *scope, body []byte) *Error
}

// Roles that may ask for something. Who holds the cluster key always may.
var (
	forFiles  = []string{"s3", "nfs", "mount", "ui", "admin"}
	forS3     = []string{"s3"}
	forPeople = []string{"ui", "admin"} // looking after the cluster
	forAdmin  = []string{"admin"}
	forMaster []string // only the active one, for itself
)

func in[T any](fn func(s *scope, r *T) *Error) func(*scope, []byte) *Error {
	return func(s *scope, body []byte) *Error {
		var r T
		if err := unmarshal(body, &r); err != nil {
			return errf(Invalid, "request: %v", err)
		}
		return fn(s, &r)
	}
}

func allowed(*scope, []byte) *Error { return nil }

// commands has every operation of ops, and those that the active master makes
// into one of them.
var commands = map[string]access{
	// S3 makes and deletes buckets for its admins. A limited key doesn't: its
	// buckets are for others to make.
	"bucket-create":    {[]string{"s3", "ui", "admin"}, nil},
	"bucket-delete":    {[]string{"s3", "ui", "admin"}, nil},
	"bucket-update":    {forPeople, nil},
	"bucket-objects":   {[]string{"s3", "ui", "admin"}, nil}, // which S3 changes for its admins too
	"bucket-lifecycle": {[]string{"s3", "ui", "admin"}, nil},
	"bucket-policy":    {[]string{"s3", "ui", "admin"}, nil},
	"snapshot-rules":   {forPeople, nil},
	"snapshot": {forPeople, in(func(s *scope, r *TakeSnapshot) *Error {
		if r.Due {
			return errf(Denied, "only the active master makes those that are due")
		}
		return nil
	})},
	"snapshot-delete": {forPeople, nil},
	"snapshots-drop":  {forMaster, nil},

	"make": {forFiles, in(func(s *scope, r *Make) *Error {
		if err := s.file(r.Parent, true); err != nil {
			return err
		}
		return firstOf(s.number(r.Ino), s.receipts(r.Receipts))
	})},
	"link": {forFiles, in(func(s *scope, r *Link) *Error { return firstOf(s.file(r.Ino, true), s.file(r.Parent, true)) })},
	"inos": {forFiles, func(s *scope, _ []byte) *Error {
		if !slices.ContainsFunc(s.Key.Grants, func(g Grant) bool { return g.Write }) {
			return errf(Denied, "the key %s may only read", s.Key.Name)
		}
		return nil
	}},
	"hold":          {forFiles, in(func(s *scope, r *Hold) *Error { return s.file(r.Dir, true) })},
	"setattr":       {forFiles, in(func(s *scope, r *SetAttr) *Error { return s.file(r.Ino, true) })},
	"journal-open":  {forFiles, in(func(s *scope, r *OpenJournal) *Error { return s.file(r.Ino, true) })},
	"journal-close": {forFiles, in(func(s *scope, r *CloseJournal) *Error { return s.file(r.Ino, true) })},
	"patch": {forFiles, in(func(s *scope, r *Patch) *Error {
		if r.By != nil && r.By.Taker {
			return errf(Denied, "only the active master takes a journal in")
		}
		return firstOf(s.file(r.Ino, true), s.receipts(r.Receipts))
	})},
	"truncate": {forFiles, in(func(s *scope, r *Truncate) *Error {
		return firstOf(s.file(r.Ino, true), s.receipts(r.Receipts))
	})},
	"fold":    {forFiles, in(func(s *scope, r *Fold) *Error { return firstOf(s.file(r.Ino, true), s.receipts(r.Receipts)) })},
	"build":   {forFiles, in(func(s *scope, r *Build) *Error { return s.bucket(r.Bucket, true) })},
	"discard": {forFiles, in(func(s *scope, r *Discard) *Error { return s.file(r.Ino, true) })},
	"put-object": {forFiles, in(func(s *scope, r *PutObject) *Error {
		err := s.bucket(r.Bucket, true)
		if err == nil && r.Parent != 0 {
			err = s.file(r.Parent, true)
		}
		if err == nil && r.Ino != 0 {
			err = s.file(r.Ino, true)
		}
		if err == nil && r.Upload != "" { // which it ends
			err = s.upload(r.Upload, true)
		}
		return firstOf(err, s.receipts(r.Receipts))
	})},
	"remove": {forFiles, in(func(s *scope, r *Remove) *Error { return s.file(r.Parent, true) })},
	"remove-many": {forFiles, in(func(s *scope, r *RemoveMany) *Error {
		var last uint64
		for _, x := range r.Items {
			if x.Parent == last {
				continue
			}
			last = x.Parent
			if _, ok := s.v.t.inode(x.Parent); !ok {
				continue // refused by itself
			}
			if err := s.file(x.Parent, true); err != nil {
				return err
			}
		}
		return nil
	})},
	"remove-tree":   {forFiles, in(func(s *scope, r *RemoveTree) *Error { return s.file(r.Parent, true) })},
	"trees-drop":    {forMaster, nil},
	"remove-object": {forFiles, in(func(s *scope, r *RemoveObject) *Error { return s.bucket(r.Bucket, true) })},
	"mark-object":   {forFiles, in(func(s *scope, r *MarkObject) *Error { return s.bucket(r.Bucket, true) })},
	"versions-drop": {forPeople, in(func(s *scope, r *DropVersions) *Error { return s.bucket(r.Bucket, true) })},
	"rename": {forFiles, in(func(s *scope, r *Rename) *Error {
		return firstOf(s.file(r.FromParent, true), s.file(r.ToParent, true))
	})},
	"copy-pieces": {forFiles, in(func(s *scope, r *CopyPieces) *Error { return firstOf(s.file(r.From, false), s.file(r.To, true)) })},
	"copy": {forFiles, in(func(s *scope, r *CopyFiles) *Error {
		mine := map[uint64]bool{} // those that this makes
		for _, x := range r.Items {
			if x.From == 0 {
				if mine[x.Ino] {
					continue
				}
				if err := s.file(x.Ino, true); err != nil {
					return err
				}
				continue
			}
			if !mine[x.Parent] {
				if err := s.file(x.Parent, true); err != nil {
					return err
				}
			}
			if !mine[x.From] {
				if err := s.file(x.From, false); err != nil {
					return err
				}
			}
			if err := s.number(x.Ino); err != nil {
				return err
			}
			mine[x.Ino] = true
		}
		return nil
	})},
	"clone": {forFiles, in(func(s *scope, r *Clone) *Error { return firstOf(s.file(r.From, false), s.file(r.Ino, true)) })},

	"promote": {forFiles, in(func(s *scope, r *Promote) *Error {
		for _, ino := range r.Inos {
			if err := s.file(ino, true); err != nil {
				return err
			}
		}
		return nil
	})},

	"upload-start": {forFiles, in(func(s *scope, r *StartUpload) *Error { return s.bucket(r.Bucket, true) })},
	"upload-part": {forFiles, in(func(s *scope, r *PutPart) *Error {
		return firstOf(s.upload(r.Upload, true), s.file(r.Part.Ino, true))
	})},
	"upload-end": {forFiles, in(func(s *scope, r *EndUpload) *Error { return s.upload(r.ID, true) })},

	// Whose session it is is looked at for every key, limited or not.
	"session-open":  {forFiles, allowed},
	"session-renew": {forFiles, allowed},
	"session-end":   {forFiles, allowed},

	// Reading needs no lock, so who may only read gets none. Giving back what the
	// session has is always possible.
	"lock":       {forFiles, in(func(s *scope, r *TakeLock) *Error { return s.file(r.Ino, true) })},
	"unlock":     {forFiles, in(func(s *scope, r *DropLock) *Error { return s.file(r.Ino, false) })},
	"unlock-all": {forFiles, allowed},
	"lock-give":  {forFiles, in(func(s *scope, r *GiveLocks) *Error { return s.file(r.Ino, false) })},

	"user-new":        {forPeople, nil}, // becomes user-put
	"user-put":        {forMaster, nil},
	"user-delete":     {forPeople, nil},
	"server-drain":    {forPeople, nil},
	"server-tag":      {forPeople, nil},
	"maintenance":     {forPeople, nil},
	"journal-give-up": {forPeople, nil}, // which isn't put in the log as such
	"server-forget":   {forPeople, nil}, // the master looks first whether it may be

	// Whoever has the UI's key can make a token that looks after the cluster, and
	// with that keys. See "What a stolen key can do" in docs/design.md.
	"token-new":    {forPeople, nil}, // becomes key-put
	"token-revoke": {forPeople, nil},

	"key-new":     {forAdmin, nil}, // becomes key-put
	"key-put":     {forMaster, nil},
	"key-renewed": {forMaster, nil},
	"user-rekey":  {forMaster, nil},
	"key-revoke":  {forAdmin, nil},
	"key-allow":   {forAdmin, nil},

	"init":              {forMaster, nil},
	"timing":            {forMaster, nil},
	"level":             {forMaster, nil},
	"server-put":        {forMaster, nil},
	"copies-add":        {forMaster, nil},
	"copies-lose":       {forMaster, nil},
	"condemn":           {forMaster, nil},
	"condemn-unused":    {forMaster, nil},
	"condemn-leftovers": {forMaster, nil},
	"deleted":           {forMaster, nil},
	"purge":             {forMaster, nil},
	"expire":            {forMaster, nil},
	"lifecycle-done":    {forMaster, nil},
	"fill":              {forMaster, nil},
	"journal-seal":      {forMaster, nil},
	"journal-taken":     {forMaster, nil},
}

// asking has every query, those too that the active master answers itself.
var asking = map[string]access{
	"inode":   {forFiles, in(func(s *scope, q *QInode) *Error { return s.file(q.Ino, false) })},
	"lookup":  {forFiles, in(func(s *scope, q *QLookup) *Error { return s.file(q.Parent, false) })}, // ".." stays in the bucket
	"path":    {forFiles, in(func(s *scope, q *QPath) *Error { return s.bucket(q.Bucket, false) })},
	"readdir": {forFiles, in(func(s *scope, q *QReadDir) *Error { return s.file(q.Ino, false) })},
	"list":    {forFiles, in(func(s *scope, q *QList) *Error { return s.bucket(q.Bucket, false) })},
	// Also is answered only for files in the same folder.
	"version":     {forFiles, in(func(s *scope, q *QVersion) *Error { return s.bucket(q.Bucket, false) })},
	"versions":    {forFiles, in(func(s *scope, q *QVersions) *Error { return s.bucket(q.Bucket, false) })},
	"pieces":      {forFiles, in(func(s *scope, q *QPieces) *Error { return s.file(q.Ino, false) })},
	"bucket":      {forFiles, in(func(s *scope, q *QBucket) *Error { return s.bucket(q.Name, false) })},
	"buckets":     {forFiles, allowed}, // see Trim
	"lifecycle":   {forFiles, in(func(s *scope, q *QLifecycle) *Error { return s.bucket(q.Bucket, false) })},
	"policy":      {forFiles, in(func(s *scope, q *QPolicy) *Error { return s.bucket(q.Bucket, false) })}, // S3 servers with keys for some buckets too
	"snapshots":   {forFiles, in(func(s *scope, q *QSnapshots) *Error { return s.bucket(q.Bucket, false) })},
	"differences": {forFiles, in(func(s *scope, q *QDifferences) *Error { return s.bucket(q.Bucket, false) })},
	"upload":      {forFiles, in(func(s *scope, q *QUpload) *Error { return s.upload(q.ID, false) })},
	"uploads":     {forFiles, in(func(s *scope, q *QUploads) *Error { return s.bucket(q.Bucket, false) })},
	"test-lock":   {forFiles, in(func(s *scope, q *QTestLock) *Error { return s.file(q.Ino, false) })},
	"info":        {forFiles, allowed},
	"users":       {forPeople, nil},
	"login":       {forPeople, nil},
	"keys":        {forAdmin, nil},

	"allocate":    {forFiles, in(func(s *scope, q *QAllocate) *Error { return s.bucketID(q.Bucket, true, NoBucket) })},
	"signing-key": {forS3, allowed},    // the master gives only those of users that can do no more than the key
	"status":      {forFiles, allowed}, // see Trim
	"balance":     {forPeople, nil},
}

func firstOf(l ...*Error) *Error {
	for _, e := range l {
		if e != nil {
			return e
		}
	}
	return nil
}

// ---- finding the bucket

// bucket is for what names one. One that the key has no right to is as if it
// wasn't there.
func (s *scope) bucket(name string, write bool) *Error {
	switch {
	case !s.Key.sees(name):
		return errf(NoBucket, "%s", name)
	case write && !s.Key.writes(name):
		return errf(Denied, "the key %s may only read bucket %s", s.Key.Name, name)
	}
	return nil
}

func (s *scope) bucketID(id uint32, write bool, none Code) *Error {
	b, ok := s.v.t.bucketByID(id)
	if !ok || !s.Key.sees(b.Name) {
		return errf(none, "")
	}
	return s.bucket(b.Name, write)
}

// file is for what names a file or folder by its number.
func (s *scope) file(ino uint64, write bool) *Error {
	i, ok := s.v.t.inode(ino)
	if !ok {
		return errf(Stale, "%d", ino)
	}
	return s.bucketID(i.Bucket, write, Stale)
}

func (s *scope) upload(id string, write bool) *Error {
	u, ok := load[Upload](s.v.t, key(kUpload, []byte(id)))
	if !ok {
		return errf(NoEntry, "upload %s", id)
	}
	return s.bucketID(u.Bucket, write, NoEntry)
}

// number is for a file to be made with a number. If that was given to somebody
// else, theirs couldn't be made any more.
func (s *scope) number(ino uint64) *Error {
	if ino != 0 && !s.v.t.numbered(ino, s.Key.ID) {
		return errf(Stale, "%d", ino)
	}
	return nil
}

// storing are the commands that come with receipts, all of them as "r".
// What they are here for is to leave receipts out: see WithoutBad.
var storing = map[string]func(a *Asker, body []byte) ([]byte, error){
	"make":       without(func(r *Make) *[]Receipt { return &r.Receipts }),
	"patch":      without(func(r *Patch) *[]Receipt { return &r.Receipts }),
	"truncate":   without(func(r *Truncate) *[]Receipt { return &r.Receipts }),
	"fold":       without(func(r *Fold) *[]Receipt { return &r.Receipts }),
	"put-object": without(func(r *PutObject) *[]Receipt { return &r.Receipts }),
}

func without[T any](in func(*T) *[]Receipt) func(*Asker, []byte) ([]byte, error) {
	return func(a *Asker, body []byte) ([]byte, error) {
		r := new(T)
		if err := unmarshal(body, r); err != nil {
			return nil, errf(Invalid, "request: %v", err)
		}
		l := in(r)
		n := len(*l)
		if *l = slices.DeleteFunc(*l, func(x Receipt) bool { return a.Proved == nil || !a.Proved(&x) }); len(*l) == n {
			return body, nil
		}
		return Encode(r), nil
	}
}

// WithoutBad takes the receipts that aren't good out of a command that is asked
// for again. Refused for them, who asks would take it for not done and do it
// anew, while the first attempt may be on its way through the log, with receipts
// that were good then. Without them the log says what is true: it gives the first
// answer if there is one, and else which chunks aren't stored.
func (a *Asker) WithoutBad(c *Command) (*Command, error) {
	f := storing[c.Op]
	if a.Cluster || !c.Again || c.Session == 0 || f == nil {
		return c, nil
	}
	b, err := f(a, c.Body)
	if err != nil {
		return nil, err
	}
	x := *c
	x.Body = b
	return &x, nil
}

// stored is as much of those as it takes to look at the receipts.
type stored struct {
	Receipts []Receipt `msgpack:"r"`
}

// receipts have to be genuine. A made up one would take the place of the record
// of a real copy, which would then be deleted, also for other buckets that have
// the same content.
func (a *Asker) receipts(l []Receipt) *Error {
	var bad []Hash
	for i := range l {
		if (a.Proved == nil || !a.Proved(&l[i])) && !slices.Contains(bad, l[i].Hash) {
			bad = append(bad, l[i].Hash)
		}
	}
	if len(bad) > 0 {
		return &Error{Code: NeedChunks, Text: "receipts that aren't good any more", Chunks: bad}
	}
	return nil
}

// ---- asking

func (a *Asker) role(t map[string]access, what string) (access, *Error) {
	if a.Key == nil {
		return access{}, errf(Denied, "nobody may ask that")
	}
	x, ok := t[what]
	if !ok || !slices.ContainsFunc(a.Key.Roles, func(r string) bool { return slices.Contains(x.may, r) }) {
		return x, errf(Denied, "the key %s may not ask for %s", a.Key.Name, what)
	}
	if a.Key.Limited && x.limited == nil && !(a.Key.controls() && slices.Contains(x.may, "admin")) {
		return x, errf(Denied, "the key %s is for some buckets only, and may not ask for %s", a.Key.Name, what)
	}
	return x, nil
}

// MayCommand says whether somebody may ask for a command. It returns nil, an
// *Error, or what went wrong with the disk. owner is the key that a session belongs
// to, for those that are known already, and is told of others.
func (s *State) MayCommand(a *Asker, c *Command, owner Owners) error {
	if a.Cluster {
		return nil
	}
	x, e := a.role(commands, c.Op)
	if e != nil {
		return e
	}
	if e := a.mayBypass(c); e != nil {
		return e
	}
	ids := []uint64{c.Session}
	switch c.Op {
	case "session-renew":
		var r RenewSession
		if Decode(c.Body, &r) != nil {
			return errf(Invalid, "request")
		}
		ids = append(ids, r.ID)
	case "session-end":
		var r EndSession
		if Decode(c.Body, &r) != nil {
			return errf(Invalid, "request")
		}
		ids = append(ids, r.ID)
	}
	if !a.Key.Limited && storing[c.Op] != nil { // a limited key's are looked at with all the rest
		var r stored
		if err := unmarshal(c.Body, &r); err != nil {
			return errf(Invalid, "request: %v", err)
		}
		if err := a.receipts(r.Receipts); err != nil {
			return err
		}
	}
	if !a.Key.Limited && !slices.ContainsFunc(ids, func(id uint64) bool {
		if id == 0 {
			return false
		}
		k, ok := owner.Get(id)
		return !ok || k != a.Key.ID
	}) {
		return nil // nothing to look up
	}
	var no *Error
	err := s.View(func(v *View) error {
		var sess *Session
		for n, id := range ids {
			if id == 0 {
				continue
			}
			x, ok := v.Session(id)
			if !ok {
				continue // which is said when it is carried out
			}
			if x.Key != a.Key.ID {
				no = errf(Denied, "session %d is another's", id)
				return nil
			}
			owner.Set(id, x.Key)
			if n == 0 {
				sess = x
			}
		}
		if !a.Key.Limited || x.limited == nil {
			return nil
		}
		if c.Session == 0 {
			if c.Op != "session-open" && c.Op != "session-renew" && c.Op != "session-end" {
				no = errf(Denied, "the key %s needs a session", a.Key.Name)
			}
			return nil
		}
		if sess == nil {
			return nil // it is refused for that
		}
		// Asked before, it is only answered again. What it was about may be gone.
		if _, ok := v.t.get(key(kAnswer, be8(c.Session), be8(c.Seq))); ok {
			return nil
		}
		no = x.limited(&scope{a, v, sess}, c.Body)
		if y := c.Rely; no == nil && y != nil {
			no = (&scope{a, v, sess}).bucketID(y.Bucket, true, NoBucket)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return fail(no)
}

// mayBypass refuses to end a lock in governance mode for a key that isn't one of
// an S3 server, which asks that only for its admins, or for looking after the
// cluster.
func (a *Asker) mayBypass(c *Command) *Error {
	var r struct {
		Bypass bool `msgpack:"bp"`
	}
	if c.Op != "remove-object" && c.Op != "mark-object" || a.Key.controls() {
		return nil
	}
	if Decode(c.Body, &r) != nil {
		return errf(Invalid, "request")
	}
	if r.Bypass && (a.Key.Limited || !slices.ContainsFunc(a.Key.Roles, func(r string) bool { return r == "s3" || r == "ui" || r == "admin" })) {
		return errf(Denied, "the key %s may not end a lock before its time", a.Key.Name)
	}
	return nil
}

// Owners remembers whose sessions are.
type Owners interface {
	Get(session uint64) (key string, ok bool)
	Set(session uint64, key string)
}

// MayQuery is the same for a query.
func (s *State) MayQuery(a *Asker, q *Query) error {
	if a.Cluster {
		return nil
	}
	x, e := a.role(asking, q.Name)
	if e != nil {
		return e
	}
	if !a.Key.Limited || x.limited == nil {
		return nil
	}
	var no *Error
	if err := s.View(func(v *View) error { no = x.limited(&scope{a, v, nil}, q.Body); return nil }); err != nil {
		return err
	}
	return fail(no)
}

// MayHold leaves out of the folders that a new watcher says it held those that it
// can't have.
func (s *State) MayHold(a *Asker, l []Held) (out []Held, err error) {
	if !a.Limited() || len(l) == 0 {
		return l, nil
	}
	err = s.View(func(v *View) error {
		x := &scope{a, v, nil}
		for _, h := range l {
			if x.file(h.Dir, true) == nil {
				out = append(out, h)
			}
		}
		return nil
	})
	return out, err
}

// ReadOnly lists the buckets that the key may only read.
func (s *State) ReadOnly(a *Asker) (out []uint32, err error) {
	if !a.Limited() || !slices.ContainsFunc(a.Key.Grants, func(g Grant) bool { return !g.Write }) {
		return nil, nil
	}
	err = s.View(func(v *View) error {
		for _, b := range v.Buckets() {
			if a.Key.sees(b.Name) && !a.Key.writes(b.Name) {
				out = append(out, b.ID)
			}
		}
		return nil
	})
	return out, err
}

// Trim takes out of an answer what isn't about the key's buckets.
func (a *Asker) Trim(query string, body []byte) ([]byte, error) {
	if !a.Limited() || body == nil {
		return body, nil
	}
	switch query {
	case "buckets":
		var l []*Bucket
		if err := Decode(body, &l); err != nil {
			return nil, err
		}
		return Encode(slices.DeleteFunc(l, func(b *Bucket) bool { return !a.Key.sees(b.Name) })), nil
	case "status":
		if a.Key.controls() {
			return body, nil
		}
		// An NFS server shows how much room there is.
		var s Status
		if err := Decode(body, &s); err != nil {
			return nil, err
		}
		x := Status{Info: Info{ChunkSize: s.Info.ChunkSize}}
		for _, v := range s.Servers {
			y := ServerStatus{Server: Server{ID: v.ID}, Up: v.Up}
			for _, d := range v.DiskStats {
				y.DiskStats = append(y.DiskStats, DiskStatus{ID: d.ID, Total: d.Total, Free: d.Free, Used: d.Used, Up: d.Up})
			}
			x.Servers = append(x.Servers, y)
		}
		return Encode(&x), nil
	}
	return body, nil
}

// TrimTouched does so with what a watcher is told. Of a change that it can't be
// sure about, the watcher is told to forget everything, which says nothing.
func (s *State) TrimTouched(a *Asker, l []Touched) (out []Touched, err error) {
	if !a.Limited() || len(l) == 0 {
		return l, nil
	}
	err = s.View(func(v *View) error {
		type what int
		const (
			mine what = iota + 1
			others
			unsure
		)
		known := map[uint32]what{0: unsure}
		for _, x := range l {
			w := known[x.bucket]
			if w == 0 {
				b, ok := v.t.bucketByID(x.bucket)
				switch {
				case !ok:
					w = unsure
				case a.Key.sees(b.Name):
					w = mine
				default:
					w = others
				}
				known[x.bucket] = w
			}
			switch {
			case w == mine || x.All:
				out = append(out, x)
			case w == unsure && len(x.Keys) > 0:
				out = append(out, Touched{Index: x.Index, All: true})
			}
		}
		// It has to say that it knows of the last one.
		if n := l[len(l)-1].Index; len(out) == 0 || out[len(out)-1].Index != n {
			out = append(out, Touched{Index: n})
		}
		return nil
	})
	return out, err
}

// MaySign says whether a limited key may check the signatures of an S3 user. With
// that it could sign as well, and be that user at another S3 server. So only of
// one that can do no more than the key itself.
func (a *Asker) MaySign(u *User) bool {
	if !a.Limited() {
		return true
	}
	return !u.Admin && !slices.ContainsFunc(u.Grants, func(g Grant) bool { return !a.Key.sees(g.Bucket) || g.Write && !a.Key.writes(g.Bucket) })
}
