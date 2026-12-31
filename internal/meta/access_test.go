package meta

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/sennitfs/internal/mlog"
)

// Every operation and query has an entry that says who may ask for it.
func TestAllHaveAccess(t *testing.T) {
	made := []string{"user-new", "key-new", "token-new", "journal-give-up"} // by the active master into others
	for name, o := range ops {
		a, ok := commands[name]
		if !ok {
			t.Errorf("command %q isn't in the table of who may ask", name)
		}
		if o.fromMaster && len(a.may) > 0 && name != "server-forget" { // which it looks at first
			t.Errorf("command %q is for the master itself, and may be asked for by %v", name, a.may)
		}
	}
	for name := range commands {
		if _, ok := ops[name]; !ok && !slices.Contains(made, name) {
			t.Errorf("the table has %q, which there isn't", name)
		}
	}
	byMaster := []string{"allocate", "signing-key", "status", "balance", "login"}
	for name := range queries {
		if _, ok := asking[name]; !ok {
			t.Errorf("query %q isn't in the table of who may ask", name)
		}
	}
	for name := range asking {
		if _, ok := queries[name]; !ok && !slices.Contains(byMaster, name) {
			t.Errorf("the table has query %q, which there isn't", name)
		}
	}
	// What no gateway or mount may ever ask for, written out once more.
	for _, name := range strings.Fields("bucket-update versions-drop user-new user-put user-delete server-drain server-forget journal-give-up key-new key-put key-revoke key-allow token-new token-revoke") {
		for _, r := range []string{"s3", "nfs", "mount", "chunks"} {
			if slices.Contains(commands[name].may, r) {
				t.Errorf("%s may ask for %s", r, name)
			}
		}
	}
	for _, name := range []string{"users", "keys", "balance", "login"} {
		if slices.Contains(asking[name].may, "s3") || slices.Contains(asking[name].may, "mount") || slices.Contains(asking[name].may, "nfs") {
			t.Errorf("a gateway may ask for %s", name)
		}
	}
	for _, x := range []map[string]access{commands, asking} {
		for name, a := range x {
			if slices.Contains(a.may, "chunks") {
				t.Errorf("chunk servers may ask for %s", name)
			}
		}
	}
}

type held struct {
	*testing.T
	s     *State
	index uint64
	seq   uint64
}

func (h *held) apply(session uint64, op string, body, out any) *Error {
	h.Helper()
	h.index++
	h.seq++
	c := NewCommand(op, body)
	c.Now = int64(h.index)
	if c.Session = session; session != 0 {
		c.Seq = h.seq
	}
	r, err := h.s.Apply([]mlog.Entry{{Index: h.index, Epoch: 1, Data: Encode(c)}})
	if err != nil {
		h.Fatal(err)
	}
	rep := r[0].(*Reply)
	if rep.Err == nil && out != nil {
		if err := Decode(rep.Body, out); err != nil {
			h.Fatal(err)
		}
	}
	return rep.Err
}

func (h *held) must(session uint64, op string, body, out any) {
	h.Helper()
	if err := h.apply(session, op, body, out); err != nil {
		h.Fatal(op, err)
	}
}

type noOwners struct{}

func (noOwners) Get(uint64) (string, bool) { return "", false }
func (noOwners) Set(uint64, string)        {}

// A limited key and all it might try outside its buckets.
func TestLimitedKey(t *testing.T) {
	s, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := &held{T: t, s: s}
	h.must(0, "init", &Init{ChunkSize: 1 << 20, Timing: Timing{Ticket: 1 << 40, Unused: 1 << 40, Session: 1 << 40, Removed: 1 << 40, Build: 1 << 40}}, nil)
	var mine, ro, other Bucket
	h.must(0, "bucket-create", &CreateBucket{Name: "mine", Copies: 1}, &mine)
	h.must(0, "bucket-create", &CreateBucket{Name: "readonly", Copies: 1}, &ro)
	h.must(0, "bucket-create", &CreateBucket{Name: "other", Copies: 1}, &other)
	h.must(0, "key-put", &PutKey{Key: Key{ID: "aa", Name: "laptop", Roles: []string{"mount"}, Limited: true, Grants: []Grant{{"mine", true}, {"readonly", false}}}}, nil)
	h.must(0, "key-put", &PutKey{Key: Key{ID: "bb", Name: "gate", Roles: []string{"s3"}}}, nil)
	for _, bad := range []Key{{ID: "cc", Name: "laptop", Roles: []string{"mount"}}, {ID: "aa", Name: "x", Roles: []string{"mount"}}, {ID: "", Name: "x", Roles: []string{"mount"}},
		{ID: "cc", Name: "x", Roles: []string{"admin"}, Limited: true, Grants: []Grant{{"mine", true}}}, {ID: "cc", Name: "x", Roles: []string{"mount", "chunks"}, Limited: true},
		{ID: "cc", Name: "x", Roles: []string{"mount"}, Limited: true, Grants: []Grant{{"*", true}}}, {ID: "cc", Name: "x", Roles: []string{"mount"}, Grants: []Grant{{"mine", true}}}} {
		if h.apply(0, "key-put", &PutKey{Key: bad}, nil) == nil {
			t.Errorf("made %+v", bad)
		}
	}

	var sess, theirs Session
	h.must(0, "session-open", &OpenSession{Gateway: "g", Kind: "mount", Key: "aa"}, &sess)
	h.must(0, "session-open", &OpenSession{Gateway: "g", Kind: "s3", Key: "bb"}, &theirs) // of the same name
	if err := s.View(func(v *View) error {
		if _, ok := v.Session(sess.ID); !ok {
			t.Error("another key's session of the same name ended this one's")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	file := func(b *Bucket, name string) *Inode {
		var i Inode
		h.must(0, "make", &Make{Parent: b.Root, Name: name, Kind: File}, &i)
		return &i
	}
	a, r, o := file(&mine, "a"), file(&ro, "r"), file(&other, "o")
	var given, foreign FirstIno
	h.must(sess.ID, "inos", &Inos{Count: 10}, &given)
	var more FirstIno
	h.must(sess.ID, "inos", &Inos{Count: 10}, &more) // kept with the lot before
	h.must(theirs.ID, "inos", &Inos{Count: 10}, &foreign)
	if err := s.View(func(v *View) error {
		for ino, want := range map[uint64]string{given.First - 1: "", given.First: "aa", more.First: "aa", more.First + 9: "aa", foreign.First: "bb", foreign.First + 9: "bb", foreign.First + 10: ""} {
			if v.t.numbered(ino, "aa") != (want == "aa") || v.t.numbered(ino, "bb") != (want == "bb") {
				t.Errorf("number %d isn't that of %q", ino, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.must(0, "upload-start", &StartUpload{ID: "u-mine", Bucket: "mine", Path: "x"}, nil)
	h.must(0, "upload-start", &StartUpload{ID: "u-ro", Bucket: "readonly", Path: "x"}, nil)
	h.must(0, "upload-start", &StartUpload{ID: "u-other", Bucket: "other", Path: "x"}, nil)

	key := []byte("the chunk server's")
	proof := func() []Receipt {
		r := Receipt{Hash: Hash{1}, Copy: Copy{Server: "s1", Disk: "d", Stamp: Stamp{1}}, Size: 5, At: 7}
		r.Prove(key)
		return []Receipt{r}
	}
	forged := proof()
	forged[0].Copy.Stamp[0]++
	resized := proof()
	resized[0].Size++

	limited := &Asker{Key: s.Keys().Get("aa"), Proved: func(r *Receipt) bool { return r.Proved(key) }}
	seq := uint64(1000)
	try := func(op string, body any, want Code) {
		t.Helper()
		c := NewCommand(op, body)
		seq++
		c.Session, c.Seq = sess.ID, seq
		if err := s.MayCommand(limited, c, noOwners{}); CodeOf(err) != want {
			t.Errorf("%s %+v: %v, not %q", op, body, err, want)
		}
	}
	mode := uint32(0600)
	for _, x := range []struct {
		op    string
		body  func(b *Bucket, i *Inode, up string) any
		reads bool // so that a right to read is enough
	}{
		{"make", func(b *Bucket, _ *Inode, _ string) any {
			return &Make{Parent: b.Root, Name: "n", Kind: File, Ino: given.First, Receipts: proof()}
		}, false},
		{"link", func(b *Bucket, i *Inode, _ string) any { return &Link{Ino: i.Ino, Parent: mine.Root, Name: "n"} }, false},
		{"link", func(b *Bucket, i *Inode, _ string) any { return &Link{Ino: a.Ino, Parent: b.Root, Name: "n"} }, false},
		{"hold", func(b *Bucket, _ *Inode, _ string) any { return &Hold{Dir: b.Root} }, false},
		{"setattr", func(_ *Bucket, i *Inode, _ string) any { return &SetAttr{Ino: i.Ino, Attrs: Attrs{Mode: &mode}} }, false},
		{"patch", func(_ *Bucket, i *Inode, _ string) any { return &Patch{Ino: i.Ino} }, false},
		{"truncate", func(_ *Bucket, i *Inode, _ string) any { return &Truncate{Ino: i.Ino} }, false},
		{"fold", func(_ *Bucket, i *Inode, _ string) any { return &Fold{Ino: i.Ino} }, false},
		{"build", func(b *Bucket, _ *Inode, _ string) any { return &Build{Bucket: b.Name} }, false},
		{"discard", func(_ *Bucket, i *Inode, _ string) any { return &Discard{Ino: i.Ino} }, false},
		{"put-object", func(b *Bucket, _ *Inode, _ string) any { return &PutObject{Bucket: b.Name, Path: "x"} }, false},
		{"put-object", func(b *Bucket, _ *Inode, _ string) any { return &PutObject{Bucket: "mine", Path: "x", Parent: b.Root} }, false},
		{"put-object", func(_ *Bucket, i *Inode, _ string) any { return &PutObject{Bucket: "mine", Path: "x", Ino: i.Ino} }, false},
		{"put-object", func(_ *Bucket, _ *Inode, up string) any { return &PutObject{Bucket: "mine", Path: "x", Upload: up} }, false},
		{"remove", func(b *Bucket, i *Inode, _ string) any { return &Remove{Parent: b.Root, Name: i.Name} }, false},
		{"remove-many", func(b *Bucket, i *Inode, _ string) any {
			return &RemoveMany{Items: []Remove{{Parent: mine.Root, Name: "none"}, {Parent: 1 << 40, Name: "x"}, {Parent: b.Root, Name: i.Name}}}
		}, false},
		{"remove-object", func(b *Bucket, i *Inode, _ string) any { return &RemoveObject{Bucket: b.Name, Path: i.Name} }, false},
		{"remove-object", func(b *Bucket, i *Inode, _ string) any {
			return &RemoveObject{Bucket: b.Name, Path: i.Name, Version: NullVersion}
		}, false},
		{"mark-object", func(b *Bucket, i *Inode, _ string) any {
			return &MarkObject{Bucket: b.Name, Path: i.Name, SetTags: true}
		}, false},
		{"rename", func(b *Bucket, i *Inode, _ string) any {
			return &Rename{FromParent: b.Root, FromName: i.Name, ToParent: mine.Root, ToName: "x"}
		}, false},
		{"rename", func(b *Bucket, _ *Inode, _ string) any {
			return &Rename{FromParent: mine.Root, FromName: "a", ToParent: b.Root, ToName: "x"}
		}, false},
		{"copy-pieces", func(_ *Bucket, i *Inode, _ string) any { return &CopyPieces{From: i.Ino, To: a.Ino} }, true},
		{"copy-pieces", func(_ *Bucket, i *Inode, _ string) any { return &CopyPieces{From: a.Ino, To: i.Ino} }, false},
		{"copy", func(_ *Bucket, i *Inode, _ string) any {
			return &CopyFiles{Items: []CopyItem{{Ino: given.First, Parent: mine.Root, Name: "x", From: i.Ino}}}
		}, true},
		{"copy", func(b *Bucket, _ *Inode, _ string) any {
			return &CopyFiles{Items: []CopyItem{{Ino: given.First, Parent: b.Root, Name: "x", From: a.Ino}}}
		}, false},
		{"copy", func(_ *Bucket, i *Inode, _ string) any {
			return &CopyFiles{Items: []CopyItem{{Ino: i.Ino, Attrs: &Attrs{Mode: &mode}}}}
		}, false},
		{"copy", func(_ *Bucket, i *Inode, _ string) any {
			return &CopyFiles{Items: []CopyItem{{Ino: given.First, Parent: mine.Root, Name: "x", From: a.Ino}, {Ino: given.First + 1, Parent: given.First, Name: "x", From: i.Ino}}}
		}, true},
		{"upload-start", func(b *Bucket, _ *Inode, _ string) any { return &StartUpload{ID: "new", Bucket: b.Name, Path: "x"} }, false},
		{"upload-part", func(_ *Bucket, _ *Inode, up string) any { return &PutPart{Upload: up, Part: Part{N: 1, Ino: a.Ino}} }, false},
		{"upload-part", func(_ *Bucket, i *Inode, _ string) any {
			return &PutPart{Upload: "u-mine", Part: Part{N: 1, Ino: i.Ino}}
		}, false},
		{"upload-end", func(_ *Bucket, _ *Inode, up string) any { return &EndUpload{ID: up} }, false},
		{"lock", func(_ *Bucket, i *Inode, _ string) any { return &TakeLock{Ino: i.Ino, Lock: Lock{End: 1}} }, false},
		{"unlock", func(_ *Bucket, i *Inode, _ string) any { return &DropLock{Ino: i.Ino, Lock: Lock{End: 1}} }, true},
	} {
		try(x.op, x.body(&mine, a, "u-mine"), OK)
		if want := Denied; x.reads {
			try(x.op, x.body(&ro, r, "u-ro"), OK)
		} else {
			try(x.op, x.body(&ro, r, "u-ro"), want)
		}
		c := NewCommand(x.op, x.body(&other, o, "u-other"))
		seq++
		c.Session, c.Seq = sess.ID, seq
		// As if it wasn't there: the code is that of something that isn't.
		err := s.MayCommand(limited, c, noOwners{})
		if code := CodeOf(err); code != Stale && code != NoBucket && code != NoEntry {
			t.Errorf("%s in another's bucket: %v", x.op, err)
		}
	}
	try("make", &Make{Parent: mine.Root, Name: "n", Kind: File, Ino: foreign.First}, Stale) // a number given to somebody else
	try("make", &Make{Parent: mine.Root, Name: "n", Kind: File, Ino: foreign.First + 10}, Stale)
	try("make", &Make{Parent: mine.Root, Name: "n", Kind: File, Ino: o.Ino}, Stale)
	try("make", &Make{Parent: mine.Root, Name: "n", Kind: File, Ino: given.First, Receipts: forged}, NeedChunks)
	try("patch", &Patch{Ino: a.Ino, Receipts: resized}, NeedChunks)

	// A key for all buckets needs genuine ones too, for whatever has receipts.
	// Asked again after it was done, it gets the same answer although the receipt
	// is too old by now.
	all := &Asker{Key: s.Keys().Get("bb"), Proved: limited.Proved}
	for op, body := range map[string]func(l []Receipt) any{
		"make":     func(l []Receipt) any { return &Make{Parent: mine.Root, Name: "n", Kind: File, Receipts: l} },
		"patch":    func(l []Receipt) any { return &Patch{Ino: a.Ino, Receipts: l} },
		"truncate": func(l []Receipt) any { return &Truncate{Ino: a.Ino, Receipts: l} },
		"fold":     func(l []Receipt) any { return &Fold{Ino: a.Ino, Receipts: l} },
		"put-object": func(l []Receipt) any {
			return &PutObject{Bucket: "mine", Path: "x", Receipts: l}
		},
	} {
		if !storing[op] {
			t.Errorf("%s has receipts that nobody looks at", op)
		}
		for name, x := range map[string]struct {
			l    []Receipt
			want Code
		}{"none": {nil, OK}, "good": {proof(), OK}, "forged": {forged, NeedChunks}, "resized": {resized, NeedChunks}, "unsigned": {[]Receipt{{Hash: Hash{1}, Copy: proof()[0].Copy}}, NeedChunks}} {
			for _, session := range []uint64{0, theirs.ID} {
				c := NewCommand(op, body(x.l))
				c.Session, c.Seq = session, 2000
				if err := s.MayCommand(all, c, noOwners{}); CodeOf(err) != x.want {
					t.Errorf("%s with receipts that are %s: %v, not %q", op, name, err, x.want)
				}
			}
		}
	}
	h.seq = 2999
	h.apply(theirs.ID, "patch", &Patch{Ino: a.Ino, Receipts: forged}, nil)
	c := NewCommand("patch", &Patch{Ino: a.Ino, Receipts: forged})
	c.Session, c.Seq = theirs.ID, 3000
	if err := s.MayCommand(all, c, noOwners{}); err != nil {
		t.Error("asked again:", err)
	}
	for _, op := range strings.Fields("bucket-create bucket-delete bucket-update bucket-objects versions-drop user-new user-put user-delete server-drain server-forget server-put key-new key-put key-revoke key-allow token-new token-revoke init timing condemn deleted purge nonsense") {
		try(op, struct{}{}, Denied)
	}
	try("remove-object", &RemoveObject{Bucket: "mine", Path: "a", Version: NullVersion, Bypass: true}, Denied)
	try("mark-object", &MarkObject{Bucket: "mine", Path: "a", Retain: &Retention{}, Bypass: true}, Denied)
	for role, want := range map[string]Code{"mount": Denied, "nfs": Denied, "s3": OK, "ui": OK} {
		k := &Asker{Key: &Key{ID: "ee", Name: role, Roles: []string{role}}}
		if err := s.MayCommand(k, NewCommand("remove-object", &RemoveObject{Bucket: "mine", Path: "a", Bypass: true}), noOwners{}); CodeOf(err) != want {
			t.Errorf("%s ends a lock: %v", role, err)
		}
	}
	try("inos", &Inos{Count: 1}, OK)
	try("unlock-all", &DropLocks{}, OK)
	try("session-renew", &RenewSession{ID: sess.ID}, OK)
	try("session-renew", &RenewSession{ID: theirs.ID}, Denied)
	try("session-end", &EndSession{ID: theirs.ID}, Denied)

	// Another's session is another's, for keys with all buckets too.
	for _, k := range []*Asker{limited, {Key: s.Keys().Get("bb")}} {
		c = NewCommand("build", &Build{Bucket: "mine"})
		c.Session, c.Seq = sess.ID+theirs.ID-map[string]uint64{"aa": sess.ID, "bb": theirs.ID}[k.ID()], 1
		if err := s.MayCommand(k, c, noOwners{}); CodeOf(err) != Denied {
			t.Errorf("%s uses another's session: %v", k.Key.Name, err)
		}
	}
	c = NewCommand("build", &Build{Bucket: "mine"})
	if err := s.MayCommand(limited, c, noOwners{}); CodeOf(err) != Denied {
		t.Error("without a session:", err)
	}
	// Relying on what is stored is for one of its buckets.
	c.Session, c.Seq, c.Rely = sess.ID, 5000, &Rely{Bucket: other.ID, Hashes: []Hash{{1}}}
	if err := s.MayCommand(limited, c, noOwners{}); CodeOf(err) != NoBucket {
		t.Error("relying in another's bucket:", err)
	}

	// What was done is answered again, although what it was about is gone.
	h.seq = 8000
	h.must(sess.ID, "upload-end", &EndUpload{ID: "u-mine"}, nil)
	c = NewCommand("upload-end", &EndUpload{ID: "u-mine"})
	c.Session, c.Seq = sess.ID, h.seq
	if err := s.MayCommand(limited, c, noOwners{}); err != nil {
		t.Error("asked again:", err)
	}

	for _, x := range []struct {
		q    string
		body func(b *Bucket, i *Inode, up string) any
	}{
		{"inode", func(_ *Bucket, i *Inode, _ string) any { return &QInode{i.Ino} }},
		{"lookup", func(b *Bucket, i *Inode, _ string) any { return &QLookup{b.Root, i.Name} }},
		{"lookup", func(b *Bucket, i *Inode, _ string) any { return &QLookup{b.Root, ".."} }},
		{"path", func(b *Bucket, i *Inode, _ string) any { return &QPath{Bucket: b.Name, Path: i.Name} }},
		{"readdir", func(b *Bucket, _ *Inode, _ string) any { return &QReadDir{Ino: b.Root} }},
		{"list", func(b *Bucket, _ *Inode, _ string) any { return &QList{Bucket: b.Name} }},
		{"version", func(b *Bucket, i *Inode, _ string) any { return &QVersion{Bucket: b.Name, Path: i.Name} }},
		{"versions", func(b *Bucket, _ *Inode, _ string) any { return &QVersions{Bucket: b.Name} }},
		{"pieces", func(_ *Bucket, i *Inode, _ string) any { return &QPieces{Ino: i.Ino} }},
		{"bucket", func(b *Bucket, _ *Inode, _ string) any { return &QBucket{b.Name} }},
		{"uploads", func(b *Bucket, _ *Inode, _ string) any { return &QUploads{b.Name} }},
		{"test-lock", func(_ *Bucket, i *Inode, _ string) any { return &QTestLock{Ino: i.Ino} }},
		{"upload", func(_ *Bucket, _ *Inode, up string) any { return &QUpload{ID: up} }},
	} {
		ask := func(b *Bucket, i *Inode, up string) error {
			return s.MayQuery(limited, &Query{Name: x.q, Body: Encode(x.body(b, i, up))})
		}
		if err := ask(&mine, a, "u-ro"); err != nil {
			t.Error(x.q, err)
		}
		if err := ask(&ro, r, "u-ro"); err != nil {
			t.Error(x.q, "to read:", err)
		}
		if err := ask(&other, o, "u-other"); err == nil || CodeOf(err) == Denied {
			t.Errorf("%s in another's bucket: %v", x.q, err)
		}
	}
	for q, want := range map[string]Code{"users": Denied, "keys": Denied, "balance": Denied, "nonsense": Denied, "buckets": OK, "info": OK, "status": OK, "signing-key": Denied} {
		if err := s.MayQuery(limited, &Query{Name: q}); CodeOf(err) != want {
			t.Errorf("query %s: %v", q, err)
		}
	}
	for b, want := range map[uint32]Code{mine.ID: OK, ro.ID: Denied, other.ID: NoBucket, 9999: NoBucket} {
		if err := s.MayQuery(limited, &Query{Name: "allocate", Body: Encode(&QAllocate{Bucket: b})}); CodeOf(err) != want {
			t.Errorf("allocate in %d: %v", b, err)
		}
	}
	an, err := s.RunQuery("buckets", Encode(&QBuckets{}))
	if err != nil {
		t.Fatal(err)
	}
	body, err := limited.Trim("buckets", an.Body)
	var l []*Bucket
	if err = errors.Join(err, Decode(body, &l)); err != nil || len(l) != 2 || l[0].Name != "mine" || l[1].Name != "readonly" {
		t.Errorf("buckets: %v, %v", l, err)
	}
	st := Status{Masters: []MasterStatus{{ID: "m1"}}, Members: []MemberStatus{{ID: "x"}}, Repair: RepairStatus{LostExamples: []string{"hash"}},
		Servers: []ServerStatus{{Server: Server{ID: "c1", Addr: "secret"}, Up: true, DiskStats: []DiskStatus{{Total: 5, Free: 4, Up: true}}}}}
	body, err = limited.Trim("status", Encode(&st))
	var got Status
	if err = errors.Join(err, Decode(body, &got)); err != nil || len(got.Masters)+len(got.Members)+len(got.Repair.LostExamples) != 0 || got.Servers[0].Addr != "" || got.Servers[0].DiskStats[0].Free != 4 {
		t.Errorf("status: %+v, %v", got, err)
	}

	if out, err := s.MayHold(limited, []Held{{Dir: mine.Root, Tag: 1}, {Dir: ro.Root, Tag: 2}, {Dir: other.Root, Tag: 3}, {Dir: 1 << 50, Tag: 4}}); err != nil || len(out) != 1 || out[0].Tag != 1 {
		t.Errorf("holds: %v, %v", out, err)
	}
	for _, x := range []struct {
		u  User
		ok bool
	}{{User{}, true}, {User{Admin: true}, false}, {User{Grants: []Grant{{"mine", true}, {"readonly", false}}}, true}, {User{Grants: []Grant{{"readonly", true}}}, false},
		{User{Grants: []Grant{{"other", false}}}, false}, {User{Grants: []Grant{{"*", false}}}, false}} {
		if limited.MaySign(&x.u) != x.ok {
			t.Errorf("signing for %+v", x.u)
		}
	}

	// Of what others change it is only told in its own buckets.
	var told []Touched
	s.OnChange = func(l []Touched) { told = append(told, l...) }
	h.must(0, "setattr", &SetAttr{Ino: a.Ino, Attrs: Attrs{Mode: &mode}}, nil)
	h.must(0, "make", &Make{Parent: other.Root, Name: "secret", Kind: File}, nil)
	h.must(0, "setattr", &SetAttr{Ino: r.Ino, Attrs: Attrs{Mode: &mode}}, nil)
	h.must(0, "remove", &Remove{Parent: mine.Root, Name: "a"}, nil)
	h.must(0, "bucket-create", &CreateBucket{Name: "newest", Copies: 1}, nil)
	h.must(0, "rename", &Rename{FromParent: other.Root, FromName: "secret", ToParent: other.Root, ToName: "still-secret"}, nil)
	last := h.index
	out, err := s.TrimTouched(limited, told)
	if err != nil {
		t.Fatal(err)
	}
	if len(told) != 6 || len(out) != 4 || out[3].Index != last || len(out[3].Keys) != 0 || out[3].All {
		t.Errorf("told %d, passed on %+v", len(told), out)
	}
	for _, x := range out {
		for _, k := range x.Keys {
			if _, ino, name := ParseKey(k); strings.Contains(name, "secret") || ino == other.Root || string(k) == "bnewest" {
				t.Errorf("told of %q", k)
			}
		}
	}
	// One whose bucket is gone since makes it forget, rather than miss something.
	told = nil
	h.must(0, "remove", &Remove{Parent: ro.Root, Name: "r"}, nil)
	h.must(0, "bucket-delete", &DeleteBucket{Name: "readonly"}, nil)
	if out, err = s.TrimTouched(limited, told); err != nil || len(out) != 2 || !out[0].All || !out[1].All || len(out[0].Keys)+len(out[1].Keys) != 0 {
		t.Errorf("%+v, %v", out, err)
	}

	// Rights change at once, and with the key everything goes.
	told = nil
	h.must(0, "key-allow", &AllowKey{Name: "laptop", Limited: true, Grants: []Grant{{"other", false}}}, nil)
	limited.Key = s.Keys().Get("aa")
	try("setattr", &SetAttr{Ino: o.Ino}, Denied)
	if err := s.MayQuery(limited, &Query{Name: "bucket", Body: Encode(&QBucket{"mine"})}); CodeOf(err) != NoBucket {
		t.Error("the old rights are still there:", err)
	}
	sum := s.Keys().Sum
	h.must(0, "key-revoke", &RevokeKey{Name: "laptop"}, nil)
	if s.Keys().Get("aa") != nil || string(sum) == string(s.Keys().Sum) || len(s.Keys().IDs) != 1 {
		t.Error("the key is still there")
	}
	if len(told) != 2 || !told[0].Keyed || !told[0].All || !told[1].Keyed {
		t.Errorf("gateways aren't told to forget: %+v", told)
	}
	if (&Asker{}).Key != nil || s.MayQuery(&Asker{}, &Query{Name: "info"}) == nil || s.MayCommand(&Asker{}, NewCommand("inos", &Inos{Count: 1}), noOwners{}) == nil {
		t.Error("nobody may ask")
	}
}

// The keys are read again when the state is opened, or replaced by a copy.
func TestKeysKept(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &held{T: t, s: s}
	h.must(0, "init", &Init{ChunkSize: 1 << 20}, nil)
	h.must(0, "key-put", &PutKey{Key: Key{ID: "aa", Name: "laptop", Roles: []string{"mount"}}}, nil)
	var b strings.Builder
	if err := s.Snapshot(&b); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(dir, 0, nil); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := Open(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if other.Keys().Get("aa") != nil {
		t.Fatal("there before")
	}
	if err := other.Restore(strings.NewReader(b.String())); err != nil {
		t.Fatal(err)
	}
	for _, x := range []*State{s, other} {
		if k := x.Keys().Get("aa"); k == nil || k.Name != "laptop" {
			t.Errorf("%+v", k)
		}
	}
}
