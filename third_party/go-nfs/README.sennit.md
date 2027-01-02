# SennitFS's copy of go-nfs

A copy of the patched go-nfs in knot (see README.knot.md), which comes from
github.com/willscott/go-nfs. The licence is Apache 2.0, in LICENSE. Changes made
for SennitFS are marked `sennit:` in the code, and are all listed here.

## Why

go-nfs identifies files by path. SennitFS has several servers for the same files.
File handles must mean the same on all of them and must survive renames, so
SennitFS identifies files by inode number. This copy therefore has a second
interface that uses inode numbers directly, instead of disguising them as paths.

## Added files

- `sennit_backend.go`: `Backend`, a filesystem that identifies files by inode number.
  `Server.Backend` set to one is used instead of `Server.Handler`. Also the
  credential of a request (`Cred`), what a file's mode allows it (`Attr.May` and
  others, and ACCESS), and MOUNT. The Backend checks permissions, except for
  NFSv4's OPEN of an existing file.
- `sennit_v3.go`: the NFSv3 procedures over a Backend. Unlike the originals,
  they support EXCLUSIVE creates, pass the caller's credential, return a new file's
  handle, and never claim to know the attributes from before a change (other servers
  make changes too).
- `sennit_v4.go`: the NFSv4.0 operations that touch files, over a Backend. Open
  and lock state is stored under the inode number in decimal. EXCLUSIVE4, GUARDED4 and
  LOOKUPP work. change_info is never called atomic. Reclaiming a lock is refused
  (NO_GRACE): locks end with the cluster session, not with a server's restart.
  `Server.ExpireNFSv4State` ends the state of all clients immediately, and
  `Server.SweepNFSv4State` ends the state of clients that have gone away.
- `sennit_opens.go`: tracks what a file was opened for. Writing with a read-only open
  gives OPENMODE. CLOSE releases the locks taken under the open, and answers a
  client that repeats the request. Opens that deny access to others are refused
  (NOTSUPP), as this could not be enforced on other servers of the same files.
- `sennit_xdr.go`: writes the types a listing consists of without reflection, which
  took most of the time a listing took.

## Changed files

- `sennit_budget.go`: limits how much memory requests can hold (`MaxRequestBytes`).
- `server.go`: the fields `MaxRequestBytes`, `Backend`, `MapCred`, `NFSv4Lease` and `OnPanic`.
- `file.go`, `nfs4_attrs.go`: `SetFileAttributes` says whether a time should be the
  server's (`AtimeNow`, `MtimeNow`), which takes less permission to set.
- `conn.go`: a request can be at most 2 MiB, not 16, and can come in several
  fragments; requests go to the Backend if there is one; a panic in a handler is
  reported to `OnPanic` when set.
- `nfs4.go`: a Backend's operations are used if there is one, also for VERIFY and
  NVERIFY; more statuses; JUKEBOX becomes DELAY.
- `nfs4_attrs.go`: setting a read-only attribute gives INVAL, as do
  nanoseconds of a second or more; anything after the attributes gives BADXDR.
- `nfs4_state.go`: the locker is called without the state's mutex (`unlocked`), as
  it may have to ask other machines. After getting a lock, the client is checked
  again, as its state may have ended in the meantime. A locker's error can carry a
  status (`nfs4LockerError`).

The code that uses paths is unchanged, and so are its tests. Run them from
SennitFS's own module: `go test github.com/willscott/go-nfs`.
