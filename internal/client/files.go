package client

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"

	"github.com/paularlott/sennitfs/internal/meta"
)

// One method for each request; see the types in package meta for what they
// mean and which errors they give (meta.CodeOf).

func do[T any](c *Client, ctx context.Context, op string, body any) (*T, error) {
	out := new(T)
	if err := c.Do(ctx, op, body, out); err != nil {
		return nil, err
	}
	return out, nil
}

func ask[T any](c *Client, ctx context.Context, name string, q any) (*T, error) {
	out := new(T)
	if err := c.Query(ctx, name, q, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Inode returns a file. What it and the others here return must not be changed.
func (c *Client) Inode(ctx context.Context, ino uint64) (*meta.Inode, error) {
	if i := c.mem.inode(ino); i != nil {
		return i, nil
	}
	i := &meta.Inode{}
	t, at, err := c.query(ctx, "inode", &meta.QInode{Ino: ino}, i)
	if err != nil {
		return nil, err
	}
	c.mem.got(t, at, func() { c.mem.putInode(i, at) })
	return c.asHere(i), nil
}

func (c *Client) Lookup(ctx context.Context, parent uint64, name string) (*meta.Inode, error) {
	if i, gone := c.mem.lookup(parent, name); i != nil {
		return i, nil
	} else if gone {
		return nil, &meta.Error{Code: meta.NoEntry, Text: name}
	}
	if err := c.mem.placed(ctx, parent); err != nil {
		return nil, err
	}
	if c.mem.lacks(parent) { // with this all its names are known again
		if _, err := c.Inode(ctx, parent); err != nil {
			return nil, err
		}
		if i, gone := c.mem.lookup(parent, name); i != nil {
			return i, nil
		} else if gone {
			return nil, &meta.Error{Code: meta.NoEntry, Text: name}
		}
	}
	if c.mem.missed(parent) { // more will be asked for
		if _, err := c.readDir(ctx, parent, "", listAhead); err == nil {
			if i, gone := c.mem.lookup(parent, name); i != nil {
				return i, nil
			} else if gone {
				return nil, &meta.Error{Code: meta.NoEntry, Text: name}
			}
		}
	}
	i := &meta.Inode{}
	t, at, err := c.query(ctx, "lookup", &meta.QLookup{Parent: parent, Name: name}, i)
	if meta.CodeOf(err) == meta.NoEntry {
		c.mem.got(t, at, func() { c.mem.putEntry(parent, name, 0, at) })
	}
	if err != nil {
		return nil, err
	}
	c.mem.got(t, at, func() {
		c.mem.putInode(i, at)
		if name != ".." {
			c.mem.putEntry(parent, name, i.Ino, at)
		}
	})
	return c.asHere(i), nil
}

// Path finds what an S3 key names.
func (c *Client) Path(ctx context.Context, bucket, path string) (*meta.Inode, error) {
	return c.PathFor(ctx, &meta.QPath{Bucket: bucket, Path: path})
}

// PathFor is Path for a user, who has to be allowed to get there.
func (c *Client) PathFor(ctx context.Context, q *meta.QPath) (*meta.Inode, error) {
	return ask[meta.Inode](c, ctx, "path", q)
}

// ReadDir lists a folder a page at a time; after is the EntryKey of the last one had.
func (c *Client) ReadDir(ctx context.Context, ino uint64, after string, max int) (*meta.DirPage, error) {
	if after == "" {
		c.ahead.wait(ctx, ino)
	}
	p := c.takePage(ctx, ino, after, max)
	if p == nil {
		var err error
		if p, err = c.listDir(ctx, ino, after, max); err != nil {
			return nil, err
		}
	}
	c.fetchPage(ino, p, max)
	c.ahead.listed(ino, after != "", p.List)
	if after == "" {
		c.ahead.walked(ino, p.List)
	}
	return p, nil
}

// listDir is ReadDir when it isn't a program that asks, whose next steps could be
// told from that.
func (c *Client) listDir(ctx context.Context, ino uint64, after string, max int) (*meta.DirPage, error) {
	if err := c.mem.settleDir(ctx, ino); err != nil {
		return nil, err
	}
	p := c.mem.list(ino, after, max)
	if p == nil {
		var err error
		if p, err = c.readDir(ctx, ino, after, max); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// readDir asks the master.
func (c *Client) readDir(ctx context.Context, ino uint64, after string, max int) (*meta.DirPage, error) {
	p := &meta.DirPage{}
	t, at, err := c.query(ctx, "readdir", &meta.QReadDir{Ino: ino, After: after, Max: max}, p)
	if err != nil {
		return nil, err
	}
	if after == "" && !p.More {
		c.mem.listed(t, at, ino, p.List)
	} else {
		c.mem.got(t, at, func() {
			for _, i := range p.List {
				c.mem.putInode(i, at)
				c.mem.putEntry(ino, i.Name, i.Ino, at)
			}
		})
	}
	for n, i := range p.List {
		p.List[n] = c.asHere(i)
	}
	return p, nil
}

func (c *Client) List(ctx context.Context, q *meta.QList) (*meta.Listing, error) {
	return ask[meta.Listing](c, ctx, "list", q)
}

func (c *Client) Bucket(ctx context.Context, name string) (*meta.Bucket, error) {
	return ask[meta.Bucket](c, ctx, "bucket", &meta.QBucket{Name: name})
}

func (c *Client) Buckets(ctx context.Context) ([]*meta.Bucket, error) {
	var l []*meta.Bucket
	_, _, err := c.query(ctx, "buckets", &meta.QBuckets{}, &l)
	return l, err
}

func (c *Client) CreateBucket(ctx context.Context, r *meta.CreateBucket) (*meta.Bucket, error) {
	return do[meta.Bucket](c, ctx, "bucket-create", r)
}

func (c *Client) UpdateBucket(ctx context.Context, r *meta.UpdateBucket) (*meta.Bucket, error) {
	return do[meta.Bucket](c, ctx, "bucket-update", r)
}

func (c *Client) DeleteBucket(ctx context.Context, name string) error {
	return c.Do(ctx, "bucket-delete", &meta.DeleteBucket{Name: name}, nil)
}

func (c *Client) Make(ctx context.Context, r *meta.Make) (*meta.Inode, error) {
	if err := errors.Join(c.mem.placed(ctx, r.Parent), c.settleName(ctx, r.Parent, r.Name), c.mem.touching(ctx, r.Parent)); err != nil {
		return nil, err
	}
	i := &meta.Inode{}
	var x extra
	if r.Kind == meta.Dir && !c.mem.noDrafts() {
		// Files will be made in it.
		y := *r
		c.mem.mu.Lock()
		if y.Ino = c.mem.number(); y.Ino != 0 && c.mem.good() && len(c.mem.holds.dirs) < holdMost {
			x.hold = c.mem.newTag()
		}
		c.mem.mu.Unlock()
		r = &y
	}
	t, at, err := c.do(ctx, "make", r, i, &x)
	if x.hold != 0 && (err != nil || !x.held || i.Ino != r.Ino) {
		go c.mem.release(x.who, x.hold)
		x.hold = 0
	}
	if err != nil {
		return nil, err
	}
	if i.Kind == meta.Dir {
		c.mem.madeFolder(t, i, at)
		if x.hold != 0 {
			c.mem.granted(x.who, i.Ino, x.hold)
		}
	}
	if (i.Kind == meta.File || i.Kind == meta.Dir) && !c.mem.noDrafts() {
		c.mem.want(r.Parent)
	}
	return i, nil
}

// Link gives a file one more name.
func (c *Client) Link(ctx context.Context, ino, parent uint64, name string) (*meta.Inode, error) {
	// Before it has two, all has to be saved that is known here alone and goes by
	// its one name.
	if err := errors.Join(c.settle(ctx, ino), c.mem.placed(ctx, parent), c.settleName(ctx, parent, name), c.mem.touching(ctx, parent)); err != nil {
		return nil, err
	}
	return do[meta.Inode](c, ctx, "link", &meta.Link{Ino: ino, Parent: parent, Name: name})
}

func (c *Client) SetAttr(ctx context.Context, r *meta.SetAttr) (*meta.Inode, error) {
	if err := errors.Join(c.settle(ctx, r.Ino), c.mem.settleDir(ctx, r.Ino)); err != nil {
		return nil, err
	}
	return do[meta.Inode](c, ctx, "setattr", r)
}

// Remove removes a name from a folder: a folder with dir, anything else without.
func (c *Client) Remove(ctx context.Context, parent uint64, name string, dir bool) error {
	if err := errors.Join(c.mem.placed(ctx, parent), c.settleEntry(ctx, parent, name)); err != nil {
		return err
	}
	if err := c.mem.touching(ctx, parent); err != nil {
		return err
	}
	err := c.Do(ctx, "remove", &meta.Remove{Parent: parent, Name: name, Dir: dir}, nil)
	if err == nil && !c.mem.noDrafts() {
		if dir {
			c.mem.mu.Lock()
			c.mem.holds.gone.another()
			c.mem.mu.Unlock()
		}
		c.mem.want(parent)
	}
	return err
}

// RemoveTree removes a folder with all in it at once. What is in it goes later.
func (c *Client) RemoveTree(ctx context.Context, parent, ino uint64, name string) error {
	return c.Do(ctx, "remove-tree", &meta.RemoveTree{Parent: parent, Name: name, Ino: ino}, nil)
}

func (c *Client) RemoveObject(ctx context.Context, r *meta.RemoveObject) error {
	return c.Do(ctx, "remove-object", r, nil)
}

func (c *Client) Rename(ctx context.Context, r *meta.Rename) (*meta.Inode, error) {
	if err := errors.Join(c.mem.placed(ctx, r.FromParent), c.mem.placed(ctx, r.ToParent), c.settleEntry(ctx, r.FromParent, r.FromName), c.settleEntry(ctx, r.ToParent, r.ToName), c.mem.touching(ctx, r.FromParent, r.ToParent)); err != nil {
		return nil, err
	}
	return do[meta.Inode](c, ctx, "rename", r)
}

// settleEntry saves what is a draft at a name, or in the folder of that name.
func (c *Client) settleEntry(ctx context.Context, dir uint64, name string) error {
	if c.mem.noDrafts() {
		return nil
	}
	if err := c.settleName(ctx, dir, name); err != nil {
		return err
	}
	i, err := c.Lookup(ctx, dir, name)
	if err != nil {
		if meta.CodeOf(err) == meta.NoEntry {
			return nil // for the change to find
		}
		return err
	}
	return c.mem.settleDir(ctx, i.Ino)
}

// Lock takes a byte range lock, or fails with meta.Locked and the lock in the way.
func (c *Client) SigningKey(ctx context.Context, q *meta.QSigningKey) (*meta.SigningKey, error) {
	return ask[meta.SigningKey](c, ctx, "signing-key", q)
}

func (c *Client) Status(ctx context.Context) (*meta.Status, error) {
	return ask[meta.Status](c, ctx, "status", &meta.QStatus{})
}

func (c *Client) Users(ctx context.Context) ([]*meta.User, error) {
	l, err := ask[[]*meta.User](c, ctx, "users", &meta.QUsers{})
	if err != nil {
		return nil, err
	}
	return *l, nil
}

// PutUser makes or changes a user. With no Key it gets a new one. With no
// secret given, a user that exists keeps the one it has, and a new one gets one
// made up here, which is returned: the masters keep it encrypted and never give
// it out again.
func (c *Client) PutUser(ctx context.Context, u meta.User, secret string) (*meta.NewUser, error) {
	return c.PutAccount(ctx, u, secret, "", false)
}

// PutAccount is PutUser with a password for the web UI. With none given the user
// keeps the one they have, or with fresh gets one that is made up.
func (c *Client) PutAccount(ctx context.Context, u meta.User, secret, password string, fresh bool) (*meta.NewUser, error) {
	if u.UI != "" && password == "" && fresh {
		password = random(20)
	}
	if u.Key == "" {
		u.Key = "SN" + strings.ToUpper(random(18))
		if secret == "" {
			secret = random(40)
		}
	}
	r := &meta.NewUser{User: u, Secret: secret, Password: password}
	if err := c.Do(ctx, "user-new", r, nil); err != nil {
		return nil, err
	}
	return r, nil
}

// NewAPIToken makes the token that a user signs in to the API with, and returns it.
// The masters only keep its hash. One that the user had stops working.
func (c *Client) NewAPIToken(ctx context.Context, u meta.User) (string, error) {
	if !u.API {
		return "", &meta.Error{Code: meta.Invalid, Text: u.Name + " may not use the API"}
	}
	token := meta.NewAPIToken()
	return token, c.Do(ctx, "user-new", &meta.NewUser{User: u, APIToken: meta.HashAPIToken(token)}, nil)
}

// ChangePassword gives a user of the web UI a new password, if was is the one they
// have. Otherwise the error is Denied. All else of the user stays as it is.
func (c *Client) ChangePassword(ctx context.Context, key, was, password string) error {
	return c.Do(ctx, "user-new", &meta.NewUser{User: meta.User{Key: key}, Was: was, Password: password}, nil)
}

// Login returns the user of the web UI with this name and password. Any other gets
// the error Denied.
func (c *Client) Login(ctx context.Context, name, password string) (*meta.User, error) {
	return ask[meta.User](c, ctx, "login", &meta.QLogin{Name: name, Password: password})
}

// RevokeToken ends the token that a user has. wire.NewToken makes one.
func (c *Client) RevokeToken(ctx context.Context, user string) error {
	return c.Do(ctx, "token-revoke", &meta.RevokeToken{User: user}, nil)
}

func random(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz234567"
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = letters[b[i]%32]
	}
	return string(b)
}

func (c *Client) DeleteUser(ctx context.Context, key string) error {
	return c.Do(ctx, "user-delete", &meta.DeleteUser{Key: key}, nil)
}

// Balance has the active master even out how full the disks are now, or stop
// what was asked for.
func (c *Client) Balance(ctx context.Context, on bool) error {
	_, err := ask[struct{}](c, ctx, "balance", &meta.QBalance{On: on})
	return err
}

// NewSecret makes up an S3 secret key.
func NewSecret() string { return random(40) }

// Maintenance stops copying for what is down and evening out the disks, until it
// is over.
func (c *Client) Maintenance(ctx context.Context, on bool) error {
	return c.Do(ctx, "maintenance", &meta.SetMaintenance{On: on}, nil)
}

// DrainDisk empties one disk, by its folder or id, or takes it into use again.
func (c *Client) DrainDisk(ctx context.Context, server, disk string, drain bool) error {
	return c.Do(ctx, "server-drain", &meta.DrainServer{ID: server, Disk: disk, Drain: drain}, nil)
}

// TagServer gives tags to a chunk server, or to one of its disks, and takes some.
func (c *Client) TagServer(ctx context.Context, r *meta.TagServer) error {
	return c.Do(ctx, "server-tag", r, nil)
}

func (c *Client) DrainServer(ctx context.Context, id string, drain bool) error {
	return c.Do(ctx, "server-drain", &meta.DrainServer{ID: id, Drain: drain}, nil)
}

// ---- multipart uploads

func (c *Client) StartUpload(ctx context.Context, r *meta.StartUpload) error {
	return c.Do(ctx, "upload-start", r, nil)
}

func (c *Client) PutPart(ctx context.Context, upload string, p meta.Part) error {
	return c.Do(ctx, "upload-part", &meta.PutPart{Upload: upload, Part: p}, nil)
}

func (c *Client) EndUpload(ctx context.Context, id string) error {
	return c.Do(ctx, "upload-end", &meta.EndUpload{ID: id}, nil)
}

// Upload returns an upload, with the parts it has so far if they are wanted.
func (c *Client) Upload(ctx context.Context, id string, parts bool) (*meta.UploadReply, error) {
	return ask[meta.UploadReply](c, ctx, "upload", &meta.QUpload{ID: id, NoParts: !parts})
}

func (c *Client) Uploads(ctx context.Context, bucket string) ([]*meta.Upload, error) {
	l, err := ask[[]*meta.Upload](c, ctx, "uploads", &meta.QUploads{Bucket: bucket})
	if err != nil {
		return nil, err
	}
	return *l, nil
}

// ---- snapshots

// Snapshots lists those of a bucket, the oldest first.
func (c *Client) Snapshots(ctx context.Context, bucket string) ([]*meta.Snapshot, error) {
	var l []*meta.Snapshot
	_, _, err := c.query(ctx, "snapshots", &meta.QSnapshots{Bucket: bucket}, &l)
	return l, err
}

func (c *Client) SetSnapshots(ctx context.Context, r *meta.SetSnapshots) (*meta.Bucket, error) {
	return do[meta.Bucket](c, ctx, "snapshot-rules", r)
}

func (c *Client) TakeSnapshot(ctx context.Context, r *meta.TakeSnapshot) (*meta.Snapshot, error) {
	return do[meta.Snapshot](c, ctx, "snapshot", r)
}

func (c *Client) DeleteSnapshot(ctx context.Context, bucket, name string) error {
	return c.Do(ctx, "snapshot-delete", &meta.DeleteSnapshot{Bucket: bucket, Name: name}, nil)
}

func (c *Client) Differences(ctx context.Context, q *meta.QDifferences) (*meta.Differences, error) {
	return ask[meta.Differences](c, ctx, "differences", q)
}
