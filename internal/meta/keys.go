package meta

import (
	"bytes"
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"

	"github.com/cockroachdb/pebble/v2"
)

// The keys of the parts, as the masters know them. A part's certificate says its
// name and roles, and never changes. What is here is whether the key is still
// good and which buckets it is for, so that can change at once.

// Key is one part's key. The private key isn't here, nor anywhere but in its file.
type Key struct {
	ID    string   `msgpack:"i"` // follows from the public key
	Name  string   `msgpack:"n"`
	Roles []string `msgpack:"r"`
	// Limited holds it to the buckets in Grants. Without it, it has all.
	Limited bool    `msgpack:"l,omitempty"`
	Grants  []Grant `msgpack:"g,omitempty"`
	Created int64   `msgpack:"c"`
}

// sees says whether it has any right to a bucket.
func (k *Key) sees(bucket string) bool {
	return !k.Limited || slices.ContainsFunc(k.Grants, func(g Grant) bool { return g.Bucket == bucket })
}

func (k *Key) writes(bucket string) bool {
	return !k.Limited || slices.ContainsFunc(k.Grants, func(g Grant) bool { return g.Bucket == bucket && g.Write })
}

type (
	// NewKey is the command "key-new", which the active master turns into
	// "key-put" by signing the certificate.
	NewKey struct {
		Name    string
		Roles   []string
		Limited bool
		Grants  []Grant
		Public  []byte
	} // KeyMade
	PutKey struct {
		Key  Key     `msgpack:"k"`
		Made KeyMade `msgpack:"m"`
	} // KeyMade
	KeyMade struct {
		Cert      []byte `msgpack:"c"`
		Authority []byte `msgpack:"a"`
	}
	RevokeKey struct {
		Name string `msgpack:"n"`
	}
	AllowKey struct { // takes the place of what it might do before
		Name    string  `msgpack:"n"`
		Limited bool    `msgpack:"l"`
		Grants  []Grant `msgpack:"g"`
	}
	QKeys struct{} // "keys" -> []*Key
)

const (
	kKey = 'k' // id -> Key
	// kNumbers has whom file numbers were given to, by the last of each lot. Who
	// may do anything isn't noted.
	kNumbers = 'r' // last ino8 -> first ino8, key id
)

// Limitable says whether keys with these roles can be held to some buckets. A
// chunk server has chunks of all of them, and the UI and the command line are for
// looking after the whole cluster.
func Limitable(roles []string) bool {
	return len(roles) > 0 && !slices.ContainsFunc(roles, func(r string) bool { return r != "s3" && r != "nfs" && r != "mount" })
}

func checkGrants(roles []string, limited bool, l []Grant) *Error {
	if !limited {
		if len(l) > 0 {
			return errf(Invalid, "buckets for a key that has all")
		}
		return nil
	}
	if !Limitable(roles) {
		return errf(Invalid, "only keys for s3, nfs and mount can be for some buckets")
	}
	if len(l) > 1000 {
		return errf(TooBig, "%d buckets", len(l))
	}
	for n, g := range l {
		if !validBucket(g.Bucket) {
			return errf(Invalid, "bucket name %q", g.Bucket)
		}
		if slices.ContainsFunc(l[:n], func(o Grant) bool { return o.Bucket == g.Bucket }) {
			return errf(Invalid, "bucket %s is there twice", g.Bucket)
		}
	}
	return nil
}

func (t *tx) keyNamed(name string) *Key {
	for _, k := range all[Key](&View{t}, kKey) {
		if k.Name == name {
			return k
		}
	}
	return nil
}

func putKey(t *tx, r *PutKey) (any, *Error) {
	if r.Key.ID == "" || r.Key.Name == "" || len(r.Key.Roles) == 0 {
		return nil, errf(Invalid, "key")
	}
	if err := checkGrants(r.Key.Roles, r.Key.Limited, r.Key.Grants); err != nil {
		return nil, err
	}
	if t.keyNamed(r.Key.Name) != nil {
		return nil, errf(Exists, "a key named %s", r.Key.Name)
	}
	k := key(kKey, []byte(r.Key.ID))
	if _, ok := t.get(k); ok {
		return nil, errf(Exists, "this key, by another name")
	}
	r.Key.Created = t.now
	t.save(k, &r.Key)
	return &r.Made, nil
}

func revokeKey(t *tx, r *RevokeKey) (any, *Error) {
	k := t.keyNamed(r.Name)
	if k == nil {
		return nil, errf(NoEntry, "no key is named %s", r.Name)
	}
	t.del(key(kKey, []byte(k.ID)))
	return nil, nil
}

func allowKey(t *tx, r *AllowKey) (any, *Error) {
	k := t.keyNamed(r.Name)
	if k == nil {
		return nil, errf(NoEntry, "no key is named %s", r.Name)
	}
	if err := checkGrants(k.Roles, r.Limited, r.Grants); err != nil {
		return nil, err
	}
	k.Limited, k.Grants = r.Limited, r.Grants
	t.save(key(kKey, []byte(k.ID)), k)
	return nil, nil
}

// note remembers whom file numbers were given to. Lots that follow each other are
// kept as one.
func (t *tx) note(first, count uint64) {
	s, ok := load[Session](t, key(kSession, be8(t.sess)))
	if !ok || s.Key == "" {
		return
	}
	last := first + count - 1
	if before := key(kNumbers, be8(first-1)); first > 1 {
		if v, ok := t.get(before); ok && string(v[8:]) == s.Key {
			first = be8u(v)
			t.del(before)
		}
	}
	t.put(key(kNumbers, be8(last)), append(be8(first), s.Key...))
}

// numbered says whether a file number was given to a key.
func (t *tx) numbered(ino uint64, id string) (ok bool) {
	t.scan(key(kNumbers), key(kNumbers, be8(ino)), true, func(_, v []byte) bool {
		ok = be8u(v) <= ino && string(v[8:]) == id
		return false
	})
	return ok
}

// Keys returns the records of all, by name.
func (v *View) Keys() []*Key {
	l := all[Key](v, kKey)
	slices.SortFunc(l, func(a, b *Key) int { return cmp.Compare(a.Name, b.Name) })
	return l
}

// Keys are those that are good now, in memory. They don't change: when one does,
// there are new Keys.
type Keys struct {
	byID map[string]*Key
	IDs  []string // in order
	Sum  []byte   // of IDs, for telling whether somebody has the same
}

func (k *Keys) Get(id string) *Key { return k.byID[id] }

// SumKeys is Keys.Sum for a list of ids in order.
func SumKeys(ids []string) []byte {
	h := sha256.New()
	for _, id := range ids {
		h.Write([]byte(id + "\n"))
	}
	return h.Sum(nil)
}

// Keys returns those there are after the last entry that was applied.
func (s *State) Keys() *Keys { return s.keys.Load() }

// readKeys brings what is in memory up to date.
func (s *State) readKeys(db pebble.Reader) (err error) {
	defer func() {
		if p := recover(); p != nil {
			se, ok := p.(storeError)
			if !ok {
				panic(p)
			}
			err = se.err
		}
	}()
	x := &Keys{byID: map[string]*Key{}}
	for _, k := range all[Key](&View{&tx{b: db}}, kKey) { // in order of the ids
		x.byID[k.ID] = k
		x.IDs = append(x.IDs, k.ID)
	}
	x.Sum = SumKeys(x.IDs)
	s.keys.Store(x)
	return nil
}

// ---- receipts

// ReceiptPurpose is what a chunk server's key for its receipts is derived for
// from the cluster key.
func ReceiptPurpose(server string) string { return "receipts of " + server }

func (r *Receipt) mac(key []byte) []byte {
	var b bytes.Buffer
	b.Write(r.Hash[:])
	b.Write(r.Copy.Stamp[:])
	for _, s := range []string{r.Copy.Server, r.Copy.Disk} {
		binary.Write(&b, binary.BigEndian, uint32(len(s)))
		b.WriteString(s)
	}
	binary.Write(&b, binary.BigEndian, r.Size)
	binary.Write(&b, binary.BigEndian, r.At)
	h := hmac.New(sha256.New, key)
	h.Write(b.Bytes())
	return h.Sum(nil)[:16]
}

// Prove signs a receipt as the chunk server that has this key.
func (r *Receipt) Prove(key []byte) { r.Proof = r.mac(key) }

// Proved says whether that was done.
func (r *Receipt) Proved(key []byte) bool { return hmac.Equal(r.Proof, r.mac(key)) }

// ShortID is a key's id as it is shown.
func ShortID(id string) string {
	if _, err := hex.DecodeString(id); err != nil || len(id) < 12 {
		return id
	}
	return id[:12]
}
