# Mount

On Linux, as root:

```bash
sennit mount --config /etc/sennitfs/mount.toml --path photos /mnt
```

Without `--path` all buckets are there, each a folder. The configuration only has to have the masters and a key: a [user's token](users.md) or one for the role `mount` ([keys](keys.md)). Both can be given without a file:

```bash
sennit mount --key-file anna.token --masters node1=10.0.0.1:7700 --masters node2=10.0.0.2:7700 --masters node3=10.0.0.3:7700 /mnt
```

It runs until it is stopped or `/mnt` is unmounted.

- **Any number of machines** can mount the same bucket. What one closed or synced, the others see. Locks count between them.
- **`fsync` means it:** the content is on the write copies of the bucket, each on another machine. If the machine with the mount dies, new files closed in the last 10 ms or so without one may be missing; `--sync` prevents that, and is slower.
- **Snapshots** are in `.snapshots` of each bucket, which isn't listed: `ls /mnt/.snapshots`.

## What it keeps in memory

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
