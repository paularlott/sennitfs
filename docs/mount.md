# Mount

The mount itself only runs on Linux. [Windows](#windows) can access the same files through Samba on a Linux machine, and [Macs](#mac) through Samba or NFS.

## Linux

As root:

```bash
sennit mount --config /etc/sennitfs/mount.toml --path photos /mnt
```

This mounts one bucket. To mount several at once, see [below](#several-buckets-in-one-mount). The configuration only needs the masters and a key. The key is either a [user's token](users.md) or a key for the role `mount` ([keys](keys.md)). You can also give both without a configuration file:

```bash
sennit mount --key-file anna.token --masters node1=10.0.0.1:7700 --masters node2=10.0.0.2:7700 --masters node3=10.0.0.3:7700 /mnt
```

The command runs until you stop it or unmount `/mnt`.

**To mount automatically when the machine starts**, with the [Debian package](debian.md), write `/etc/default/sennitfs-mount-photos`, where `photos` can be any name:

```bash
FOLDER=/mnt/photos
OPTIONS=--config /etc/sennitfs/mount.toml --path photos
```

Create the folder, then run `systemctl enable --now sennitfs-mount@photos`. For services that need the files, set `After=` and `Requires=sennitfs-mount@photos.service`. The mount service only counts as started once the files are available.

- **Any number of machines** can mount the same bucket. After one machine closes or syncs a file, the others see the change a moment later, usually within 3 ms, and a new file within a second. Writes don't wait until the other machines have been told. A program that takes a lock sees everything that was done before. Locks work across machines.
- **`fsync` is reliable:** when it returns, the content is on the bucket's write copies, each on another machine. If the machine with the mount dies, new files that were closed without `fsync` in the last moment may be missing (about 10 ms, or up to 0.3 s while very many files are being created). `--sync` prevents that, but is slower.
- **`sync` and `sync -f` don't help:** Linux doesn't pass them on to a FUSE filesystem. Sync the files or their folder instead (`sync FILE FOLDER`), or unmount, which saves everything first. On Ubuntu 26.04 you must use `gnusync FILE FOLDER`: its own `sync` doesn't sync a file that you name, and still reports success.
- **If the mount process is killed** and programs that use the folder then hang, run `umount -f FOLDER`. This ends the hang even if the command says that the folder is busy. The kernel can wait forever for a mount that died while a file was being written through a memory mapping. This is rare, and no synced data is lost.
- **Snapshots** are in the folder `.snapshots` of each bucket, which isn't listed: `ls /mnt/.snapshots`.

### Several buckets in one mount

**Without `--path`, the mount shows every bucket that its key can read, each as a folder:**

```bash
sennit key create laptop --role mount --bucket photos --bucket docs:ro      # on a machine that manages the cluster
sennit mount --config /etc/sennitfs/mount.toml /mnt/sennitfs                 # on the laptop, with laptop.key
ls /mnt/sennitfs                                                             # docs  photos
```

- **Buckets that the key can't read aren't shown.** Here `photos` can be changed and `docs` only read. To see or change what a key can do, use [`sennit key list` and `sennit key allow`](keys.md).
- **New buckets appear automatically** if the key can read them. Create and delete buckets with `sennit bucket`, the web UI or S3: `mkdir` doesn't work at the top level.
- **Use one mount instead of one for each bucket.** Each mount is a process with its own memory and its own connection to the masters, which costs them a little even when it is idle. With hundreds of machines that adds up.
- **Use separate mounts** when programs on the same machine should have different rights or settings, or when you want to restart one without the other.

### Restarting a mount

**Programs that use the mount have to be restarted with it.** Until then they get errors for its files. That includes containers that have a folder of the mount as a volume: a container keeps the mount it was started with. A restart of the masters, chunk servers or gateways doesn't need this: the mount waits and goes on.

For services that start containers, add `Before=` to the mount's service, such as `Before=docker.service`, and a `TimeoutStartSec=5min`. They then start when the files are there, or after 5 minutes if the cluster can't be reached by then.

### What it keeps in memory

The mount keeps metadata of files and folders in memory, about 600 bytes for each. Up to 256 MB always stays in memory (`--meta-cache-min-mb`), and the total never exceeds 512 MB (`--meta-cache-max-mb`). Between the two, metadata that wasn't used for 30 minutes is dropped (`--meta-cache-age`). In a test with 900,000 files, the whole process used about 770 MB.

The content that was read or written most recently also stays in memory, up to 128 MB (`--content-cache-mb`), in addition to the kernel's own cache. Content that wasn't used for 30 minutes is dropped (`--meta-cache-age`). To cache more, give the mount a folder on a local disk and a size:

```bash
sennit mount --config /etc/sennitfs/mount.toml --disk-cache /var/cache/sennitfs=10GB /mnt
```

- **Several mounts and gateways can share the folder.** Content that one of them read or wrote is then available to the others. For gateways, the setting is `disk_cache` in `[s3]` and `[nfs]`.
- **The cache is never out of date**, because chunks never change: a changed file gets new chunks. The cache is kept across restarts.
- **Old content is removed automatically.** As the cache fills up, the content that wasn't used for longest is removed first. The size applies to everything that shares the folder, so set the same size everywhere.
- Writes go to the cluster first, as they do without a disk cache, and to the cache afterwards. If the cache disk is slow, full or broken, only the cache is affected.
- With a disk cache, the default for content in memory is 32 MB, which is used for reading ahead.
- Content is stored on that disk as it is in the files, and only root can read it.

## Windows

There is no mount for Windows. Instead, share a Linux mount with Samba. Samba can run on one of the servers:

```ini
[global]
server min protocol = SMB3
# Others change the files too, so Windows must not cache them for itself.
oplocks = no
level2 oplocks = no
smb2 leases = no
vfs objects = catia
ea support = no
store dos attributes = no

[photos]
path = /mnt/photos
read only = no
```

Mount the bucket on that machine as described above, and give each person an account on the machine and in Samba (`smbpasswd -a anna`). Then, on Windows:

```bat
net use P: \\10.0.0.1\photos /user:anna
```

- **Files belong to the account** that signed in, with its uid on the Linux machine.
- **Changes made elsewhere are visible:** on the Linux mount, over S3, and through another Samba server.
- **If several people work in the same folder, use one Samba server for it.** Only the server where a file is open knows that somebody has it open. With two servers, two people can open the same document, and the last to save wins.
- **File names** are found regardless of case, as Windows expects. Linux can create two names that differ only in case, and Windows then sees only one of them.
- **Many small files are slow**, at about 7 ms for each file, one after another. Copy large folder trees with [S3](s3.md) or from Linux.

`test/samba.sh` checks this with Samba's own client and two Samba servers. **It hasn't been tested with a real Windows machine yet.**

## Mac

The mount itself doesn't run on macOS. There are two other ways:

- **[NFS](nfs.md#mac)**, with a small server on the Mac. It keeps working when masters and chunk servers restart.
- **Samba**, with nothing to install on the Mac. Use the same share as for Windows. In the Finder, choose Go > Connect to Server and enter `smb://10.0.0.1/photos`. macOS stores tags and other extra information in separate files named `._name` next to the real ones, because the mount has no extended attributes. **This hasn't been tested with a real Mac yet**, only with Samba's own client.

If you only need to copy files, you can use any S3 program, such as rclone or Cyberduck.
