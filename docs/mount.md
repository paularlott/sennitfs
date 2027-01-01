# Mount

The mount itself is for Linux. [Windows](#windows) gets the same files through Samba on a Linux machine, and [Macs](#mac) through that or NFS.

## Linux

As root:

```bash
sennit mount --config /etc/sennitfs/mount.toml --path photos /mnt
```

Without `--path` all buckets are there, each a folder. The configuration only has to have the masters and a key: a [user's token](users.md) or one for the role `mount` ([keys](keys.md)). Both can be given without a file:

```bash
sennit mount --key-file anna.token --masters node1=10.0.0.1:7700 --masters node2=10.0.0.2:7700 --masters node3=10.0.0.3:7700 /mnt
```

It runs until it is stopped or `/mnt` is unmounted.

**To have it after each start of the machine**, with the [Debian package](debian.md): write `/etc/default/sennitfs-mount-photos`, where `photos` is any name,

```bash
FOLDER=/mnt/photos
OPTIONS=--config /etc/sennitfs/mount.toml --path photos
```

make the folder, and `systemctl enable --now sennitfs-mount@photos`. Services that need the files get `After=` and `Requires=sennitfs-mount@photos.service`, as it counts as started only once they are there.

- **Any number of machines** can mount the same bucket. What one closed or synced, the others see a moment later, usually within 3 ms, and a new file within a second: no change waits until they have heard of it. Who takes a lock sees all that was done before. Locks count between machines.
- **`fsync` means it:** the content is on the write copies of the bucket, each on another machine. If the machine with the mount dies, new files closed without one in the last moment may be missing (some 10 ms, or up to 0.3 s while very many are made); `--sync` prevents that, and is slower. **`sync` and `sync -f` don't help:** Linux doesn't tell a FUSE filesystem of them. Sync the files or their folder (`sync FILE FOLDER`), or unmount, which saves everything first. On Ubuntu 26.04 that has to be `gnusync FILE FOLDER`: its own `sync` doesn't sync a file it is given, and reports success.
- **If its process is killed** and programs in the folder then hang, run `umount -f FOLDER`. It ends that even if it says that the folder is busy. The kernel can wait for ever for a mount that died while a file was written through a memory mapping. It is rare, and nothing that was synced is lost.
- **Snapshots** are in `.snapshots` of each bucket, which isn't listed: `ls /mnt/.snapshots`.

### What it keeps in memory

Metadata of files and folders is kept in memory, some 600 bytes for each. Up to 256 MB stays (`--meta-cache-min-mb`), there is never more than 512 MB (`--meta-cache-max-mb`), and between the two, what wasn't used for 30 minutes is dropped (`--meta-cache-age`). With 900,000 files the whole process then took about 770 MB.

What was read or written last stays in memory too, 128 MB of it (`--content-cache-mb`), besides what the kernel keeps. What wasn't used for 30 minutes is dropped (`--meta-cache-age`). For more, give it a folder on a local disk and a size:

```bash
sennit mount --config /etc/sennitfs/mount.toml --disk-cache /var/cache/sennitfs=10GB /mnt
```

- **Several mounts and gateways can share the folder.** What one read or wrote, the others find there. For gateways it is `disk_cache` in `[s3]` and `[nfs]`.
- **It is never out of date**, as chunks never change: a changed file has others. It is still there after a restart.
- **It prunes itself.** What wasn't used for longest goes as it fills up. Its size is for all who share it, so give all the same.
- Writes go to the cluster first, as without it, and to the cache after. If that disk is slow, full or broken, only the cache suffers.
- Memory is then 32 MB unless you set it, which is for reading ahead.
- Content is on that disk as it is in the files, readable by root only.

## Windows

There is no mount for Windows. Share a Linux mount with Samba, which can be on one of the servers:

```ini
[global]
server min protocol = SMB3
# Others change the files too, so Windows must not keep them to itself.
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

Mount the bucket on that machine as above, and give each person an account there and in Samba (`smbpasswd -a anna`). Then, on Windows:

```bat
net use P: \\10.0.0.1\photos /user:anna
```

- **Files belong to the account** that signed in, with its uid on the Linux machine.
- **What others change is seen:** on the Linux mount, over S3, and through another Samba server.
- **Use one Samba server for a folder that several people work in.** "Somebody has this file open" is known only to the server they are on. With two, both can open the same document and the last to save wins.
- **Names** are found whatever their case, as Windows expects. Two that differ only in case can both be there from Linux, and Windows then sees one of them.
- **Many small files are slow**, about 7 ms each one after another. Copy large trees with [S3](s3.md) or from Linux.

`test/samba.sh` checks this with Samba's own client and two Samba servers. **It wasn't tried with a real Windows machine yet.**

## Mac

The mount itself doesn't run on macOS. There are two other ways:

- **[NFS](nfs.md#mac)**, with a small server on the Mac. It goes on when masters and chunk servers restart.
- **Samba**, with nothing to install on the Mac. Use the same share as for Windows, and in the Finder: Go > Connect to Server, `smb://10.0.0.1/photos`. macOS keeps tags and other extras of its own in files next to the real ones, named `._name`, as the mount has no extended attributes. **It wasn't tried with a real Mac yet**, only with Samba's own client.

For copying files only, any S3 program does, such as rclone or Cyberduck.
