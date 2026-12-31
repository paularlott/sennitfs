# Sennit's copy of go-nfs

A copy of the patched go-nfs in knot (see README.knot.md), which comes from
github.com/willscott/go-nfs. The licence is Apache 2.0, in LICENSE. Changes made
for Sennit are marked `sennit:` in the code, and are all listed here.

## Why

go-nfs names files by path. Sennit has several servers for the same files, whose
handles have to mean the same on all and survive renames, so there files go by
inode number. Rather than dress up numbers as paths, there is another way in.

## Added files

- `sennit_backend.go`: `Backend`, a file system that goes by inode number.
  `Server.Backend` set to one is used instead of `Server.Handler`. Also the
  credential of a request (`Cred`), what a file's mode allows it (`Attr.May` and
  others, and ACCESS), and MOUNT. Permissions are the Backend's to check, but for
  NFSv4's OPEN of a file that is there.
- `sennit_v3.go`: the NFSv3 procedures over a Backend. Unlike the others they
  know EXCLUSIVE creates, pass the caller's credential, return a new file's
  handle, and never claim to know attributes from before a change (other servers
  make changes too).
- `sennit_v4.go`: the NFSv4.0 operations that touch files, over a Backend. Open
  and lock state goes by the inode number in decimal. EXCLUSIVE4, GUARDED4 and
  LOOKUPP work. change_info is never called atomic. Reclaiming a lock is refused
  (NO_GRACE): locks end with the cluster session, not with a server's restart.
  `Server.ExpireNFSv4State` ends all clients' state at once, and
  `Server.SweepNFSv4State` that of clients which went away.

- `sennit_opens.go`: what a file was opened for: writing with an open to read is
  OPENMODE. CLOSE releases the locks had under the open, and answers a client that
  asks again. Opens that deny others something are refused (NOTSUPP), as other
  servers of the same files couldn't be kept to it.

## Changed files

- `sennit_budget.go`: a bound for what requests hold in memory (`MaxRequestBytes`).
- `server.go`: the fields `MaxRequestBytes`, `Backend`, `MapCred`, `NFSv4Lease` and `OnPanic`.
- `file.go`, `nfs4_attrs.go`: `SetFileAttributes` says whether a time is to be the
  server's (`AtimeNow`, `MtimeNow`), which takes less permission to set.
- `conn.go`: a request is of 2 MiB at most, not 16, and can come in several fragments; requests go to the Backend when there is one; a panic in a handler is
  reported to `OnPanic` when set.
- `nfs4.go`: a Backend's operations are used when there is one, also for VERIFY and
  NVERIFY; more statuses; JUKEBOX becomes DELAY.
- `nfs4_attrs.go`: setting an attribute that can only be read is INVAL, as are
  nanoseconds of a second or more; anything after the attributes is BADXDR.
- `nfs4_state.go`: the locker is called without the state's mutex (`unlocked`), as
  it may have to ask other machines. After a lock was had the client is looked at
  again, as its state may have ended meanwhile. A locker's error can carry a
  status (`nfs4LockerError`).

The code that goes by path is as it was, and so are its tests. Run them from
Sennit's own module: `go test github.com/willscott/go-nfs`.
