# NFS

For machines where the [mount](mount.md) doesn't run. On Linux the mount is 6 to 7 times as fast for many small files.

```toml
[nfs]
listen = "10.0.0.1:2049"
allow = ["10.0.0.0/24"]   # only this machine unless given
# root_squash = true
# v4_lease = "30s"        # an NFSv4 client that is gone keeps its locks a third longer than this
```

On Linux, as root. `/photos` is a bucket and `/` has them all:

```bash
mount -t nfs -o vers=4.0,proto=tcp 10.0.0.1:/photos /mnt
```

For NFSv3 use `vers=3,nolock,proto=tcp,mountproto=tcp,port=2049,mountport=2049`.

- **Who is in `allow` is believed** about who their users are, as always with NFS without Kerberos. The [key](keys.md) of the NFS server says which buckets it can serve at all.
- **Run several**, on the same machines as chunk servers for instance. A client is with one of them; an address that moves (keepalived) lets it go on with another.
- **Locks** count across all NFS servers and mounts. They are lost when the NFS server itself restarts.
- **Snapshots** are in `.snapshots` of the bucket, which isn't listed: `ls /mnt/.snapshots`.
- **Don't mount it on a Mac yet:** files, links, locks and SQLite worked over 4.0 on macOS 27.2, but the Mac itself crashed in Apple's NFS driver while servers were being killed (see [next.md](next.md)). Use [Samba](mount.md#mac).
