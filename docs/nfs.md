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
- **On a Mac** see [below](#mac).

## Mac

macOS has a fault in its own NFS driver that can crash the whole Mac: when sending a write fails, the driver goes on using memory it has already given back. Any NFS server can meet it. How the share is mounted decides whether it can happen:

```bash
sudo mount_nfs -o vers=4.0,tcp,port=2049 10.0.0.1:/photos ~/photos
```

- **Never mount with `soft`.** The Mac then gives up on a server that is slow or away, which is what leads to the fault.
- **Don't use `umount -f` while the server is away.** Bring the server back first, then unmount as usual.
- **With a mount as above** programs wait while masters, chunk servers or the NFS server restart, and then go on.

The NFS server can also run on the Mac itself, mounted from `127.0.0.1`. The Mac then talks only to that, and it finds the masters and chunk servers. It doesn't hide everything: while no master is active, programs wait for what must be saved or read. Locks are lost when the NFS server on the Mac restarts.

**This was tried in a virtual machine only**, with macOS 27.3.1 ([what was tried](testing.md#macos-as-an-nfs-client)). A Mac can also use [Samba](mount.md#mac).
