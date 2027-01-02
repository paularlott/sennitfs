# NFS

Use NFS for machines where the [mount](mount.md) doesn't run. On Linux, the mount is 6 to 7 times as fast for many small files.

```toml
[nfs]
listen = "10.0.0.1:2049"
allow = ["10.0.0.0/24"]   # default: only this machine
# root_squash = true
# v4_lease = "30s"        # locks of an NFSv4 client that is gone are released after a third longer than this
```

To mount on Linux, as root (`/photos` is a bucket, and `/` shows every bucket that the server's key can read, each as a folder):

```bash
mount -t nfs -o vers=4.0,proto=tcp 10.0.0.1:/photos /mnt
```

For NFSv3 use `vers=3,nolock,proto=tcp,mountproto=tcp,port=2049,mountport=2049`.

- **For folders with thousands of files**, add the option `rdirplus=force` on Linux, if `mount` accepts it. Linux then asks for the sizes and times along with the names. Otherwise `ls -l` can ask for each file separately, which took 11.2 seconds instead of 0.8 [in a folder with 32,000 files](benchmarks.md#folders-with-many-files).
- **The server trusts the machines in `allow`** to say who their users are, as always with NFS without Kerberos. The key of the NFS server decides which buckets it can serve at all. It is either a [user's token](users.md#production-and-development-apart) or a [key](keys.md).
- **You can run several NFS servers**, for example on the same machines as the chunk servers. Each client uses one of them. With an address that moves between servers (keepalived), a client can continue with another server.
- **Locks** work across all NFS servers and mounts. They are lost when the NFS server itself restarts.
- **Snapshots** are in the folder `.snapshots` of the bucket, which isn't listed: `ls /mnt/.snapshots`.
- **On a Mac** see [below](#mac).

## Mac

**The best way is to run an NFS server on the Mac itself**, which only that Mac uses. It finds the masters and chunk servers automatically, so when one of them restarts, programs on the Mac wait a moment and then continue.

The Mac must be able to reach the address in `listen` of every master and chunk server, as it reads and writes chunks directly. If your servers have a [storage network](configuration.md#a-separate-storage-network), the Mac doesn't need it.

1. **Create a bucket whose files belong to you, and a key for the Mac.** Do this on a machine with the cluster key. To find your uid and gid, run `id -u` and `id -g` on the Mac. They are usually 501 and 20:

   ```bash
   sennit bucket create photos --uid 501 --gid 20
   sennit key create mac --role nfs --bucket photos      # writes mac.key
   ```

2. **On the Mac**, put `sennit` and `mac.key` in a folder, and create `mac.toml` next to them:

   ```toml
   name = "mac"
   key_file = "/Users/anna/sennitfs/mac.key"
   masters = ["node1=10.0.0.1:7700", "node2=10.0.0.2:7700", "node3=10.0.0.3:7700"]
   data = "/Users/anna/sennitfs/data"
   listen = "127.0.0.1:7700"

   [nfs]
   listen = "127.0.0.1:2049"
   ```

3. **Start the server**, and leave it running:

   ```bash
   sennit run --config ~/sennitfs/mac.toml
   ```

4. **Mount the bucket:**

   ```bash
   mkdir -p ~/photos
   sudo mount_nfs -o vers=4.0,tcp,port=2049 127.0.0.1:/photos ~/photos
   ```

5. **Unmount the bucket before you stop the server:**

   ```bash
   sudo umount ~/photos
   ```

To use an NFS server on another machine instead, only do the mount step, with that machine's address in place of `127.0.0.1`. The server's `allow` must include the Mac.

**Two things can crash the whole Mac**, because of a fault in the NFS driver of macOS. This can happen with any NFS server:

- **Mounting with `soft`.** Leave this option out. Without it, the Mac waits for a server that is down. With `soft`, it gives up.
- **Running `umount -f` while the server is down.** Start the server again first, then unmount as in step 5.

Good to know:

- **While no master is active,** programs wait when they need to save or read data. In the test, they waited about 4 s after a master was killed, and up to 0.1 s during a planned restart.
- **Locks are lost** when the NFS server restarts, so close databases first.
- **This was only tested in a virtual machine**, with macOS 27.3.1 ([what was tested](testing.md#macos-as-an-nfs-client)). The Finder, sleep and changing networks were not tested.

With [Samba](mount.md#mac), you don't need to install anything on the Mac.
