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

- **Who is in `allow` is believed** about who their users are, as always with NFS without Kerberos. The key of the NFS server says which buckets it can serve at all: a [user's token](users.md#production-and-development-apart) or a [key](keys.md).
- **Run several**, on the same machines as chunk servers for instance. A client is with one of them; an address that moves (keepalived) lets it go on with another.
- **Locks** count across all NFS servers and mounts. They are lost when the NFS server itself restarts.
- **Snapshots** are in `.snapshots` of the bucket, which isn't listed: `ls /mnt/.snapshots`.
- **On a Mac** see [below](#mac).

## Mac

**Best is an NFS server on the Mac itself**, which only the Mac uses. It finds the masters and chunk servers by itself, so when one of them restarts, programs on the Mac wait a moment and go on.

1. **Make a bucket whose files are yours, and a key for the Mac.** Do this on a machine with the cluster key. `id -u` and `id -g` on the Mac say your numbers, usually 501 and 20:

   ```bash
   sennit bucket create photos --uid 501 --gid 20
   sennit key create mac --role nfs --bucket photos      # writes mac.key
   ```

2. **On the Mac**, put `sennit` and `mac.key` in a folder, and next to them `mac.toml`:

   ```toml
   name = "mac"
   key_file = "/Users/anna/sennitfs/mac.key"
   masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]
   data = "/Users/anna/sennitfs/data"
   listen = "127.0.0.1:7700"

   [nfs]
   listen = "127.0.0.1:2049"
   ```

3. **Start it**, and leave it running:

   ```bash
   sennit run --config ~/sennitfs/mac.toml
   ```

4. **Mount it:**

   ```bash
   mkdir -p ~/photos
   sudo mount_nfs -o vers=4.0,tcp,port=2049 127.0.0.1:/photos ~/photos
   ```

5. **Unmount it before you stop the server:**

   ```bash
   sudo umount ~/photos
   ```

To use an NFS server on another machine, do only the mounting, with its address in place of `127.0.0.1`. Its `allow` has to name the Mac.

**Two things can crash the whole Mac**, because of a fault in macOS' own NFS driver. That can happen with any NFS server:

- **Mounting with `soft`.** Leave it out. The Mac then waits for a server that is away, where with `soft` it gives up.
- **`umount -f` while the server is away.** Start the server again first, then unmount as in step 5.

Good to know:

- **While no master is active** programs wait for what has to be saved or read. In the test that was about 4 s after a master was killed, and up to 0.1 s when one was restarted as planned.
- **Locks are lost** when the NFS server restarts, so close databases before.
- **This was tried in a virtual machine only**, with macOS 27.3.1 ([what was tried](testing.md#macos-as-an-nfs-client)). Not tried: the Finder, sleep, and changing networks.

[Samba](mount.md#mac) needs nothing installed on the Mac.
