# Buckets

A bucket holds files and folders, and has its own settings for them. You can access the same bucket over S3, NFS and a mount.

```bash
sennit bucket create photos --uid 1000 --gid 1000
sennit bucket list
sennit bucket set photos --copies 3
sennit bucket delete photos            # only works if the bucket is empty
```

**A new bucket's top folder** belongs to root with mode 0755 by default. Ordinary users can't write there over a mount or NFS until you `chown` it.

## Permissions

This setting decides which permissions apply over S3 and in the web UI. Set it when you create a bucket, or change it later:

```bash
sennit bucket set team --permissions posix
```

| | `bucket` (the default) | `posix` |
| --- | --- | --- |
| **Over S3 and in the web UI** | Anyone with access to the bucket can access all files in it, as with other S3 storage | Owner, group and mode of files and folders also apply, as on a mount |
| **A new file belongs to** | The owner of the folder it is in, or the owner of the bucket for files at the top | The [user](users.md#uid-and-groups) who created it. A folder with setgid passes on its group |
| **Users without a uid** | Are treated like all others | Are refused, except S3 admins |
| **Mounts and NFS** | Owner, group and mode apply | The same |

- **S3 admins** and users with full access to the web UI aren't checked, like root.
- **Listings leave out** the contents of folders that the user can't read. Asking for such a folder directly is refused.
- **Multipart uploads** in a bucket with `posix` permissions are only visible to the user who started them. With `bucket`, anyone with access to the bucket sees them all, as with its files.
- **Changing the setting** doesn't change any files: every file has an owner and a mode with both settings. After changing to `posix`, use `chown` and `chmod` as root on a mount to correct existing files. After changing to `bucket`, everybody with access to the bucket can open all of it over S3.
- **If people must not see each other's files, give each their own bucket.** `posix` is for people who share a bucket. It applies to S3 and the web UI. On a mount, root on that machine can access everything that the token allows.

## Copies

Each bucket sets how many machines keep a copy of its chunks, and how many of those copies must be stored before a write is acknowledged:

```bash
sennit bucket create --copies 3 --write-copies 2 media
```

```bash
sennit bucket set media --copies 3 --write-copies 3
```

- **The chunk servers create the other copies right after the write,** from each other. In the first example the client sends 2 copies rather than 3, and can keep writing while one of three machines is down. That machine gets its copies when it is back.
- **Until then, only the write copies exist.** If all machines that hold them are permanently lost before the other copies are created, the content is lost. `sennit status` shows how many chunks are waiting for copies.
- **The default for `--write-copies` is 2,** or 1 for a bucket with a single copy. You can set it to 1, but then one dead disk can lose a file that was just saved. Set it to the same number as `--copies` to wait for all copies.
- Over S3, `CreateBucket` accepts the headers `x-sennitfs-copies` and `x-sennitfs-write-copies`. The web UI has both settings as well.
- `late_copies` in `[master]` sets how many of these remaining copies are created at the same time. The default is 32.

## Chunk size

**`--chunk-size`** sets the size of the chunks that the files of a new bucket are split into, from 4KiB to 4MiB. It can't be changed later, but you can [clone](clone.md) the files to a new bucket with another size. Over S3, use the header `x-sennitfs-chunk-size`, in bytes. The default, 1 MiB, is right for ordinary files. Use 64KiB for virtual disks and large databases: small changes in scattered places then write far less to the disks. In return, large files are written about half as fast, and need 16 times as much metadata. See [databases and virtual machines](databases.md).

## Deleting a large folder

```bash
sennit remove site:releases/2026-11
```

`rm -rf` tells the masters about each file. `sennit remove` only tells them about the folder, which is gone immediately, however large it is. The masters then delete what was in it in the background.

- **It doesn't ask first.** Only a [snapshot](snapshots.md) can bring the folder back.
- **You need a [key](keys.md)** for `admin` or `mount`, the cluster key, or a [user's token](users.md) that can write to the bucket. File permissions aren't checked.
- **It only takes `BUCKET:PATH`,** not a path in a mount. A mount can belong to another cluster than your configuration, and a symbolic link in a path can lead somewhere else. Of a symbolic link in the bucket, only the link is deleted. Mounts can still show the folder for a moment.
- **Quota and space:** the files stop counting towards the quota as they are deleted, within seconds for some ten thousand files. Their space on the disks is free after about an hour and a half, as with `rm`.
- **In buckets with [object lock](versions.md)** it is refused. Use `rm -rf` on a mount there.
- **It can't delete a whole bucket,** only a folder or file in it.
- **All masters and chunk servers need version 0.11.**

## Quota

A quota limits the total size of the files in a bucket:

```bash
sennit bucket set photos --quota 500GB
sennit bucket set photos --quota none
```

- **Each file counts once, with its size,** however many copies there are. With 2 copies, a 10 GB file uses 10 GB of the quota and 20 GB on the disks. The disk figures in `sennit status` and the web UI include all copies.
- **[Old versions](versions.md) count** as well.
- **Snapshots don't count**, but they use space on the disks. Files with holes and duplicate content count in full.
- **When the quota is reached,** S3 answers `QuotaExceeded`, and writes on a mount or over NFS fail with "disk quota exceeded". You can still change data within existing files, and delete files.
- **The quota can be exceeded by a small amount.** When several machines write at the same time, each learns about the others' writes within a second or so. Cloning a whole folder can also go over the quota. Data that was accepted is always kept.
- `df` in the bucket shows the quota as the size of the disk.

See also [where data is placed](placement.md), [tags and archiving](tags-and-archiving.md), to choose which disks, racks or sites hold the copies, [snapshots](snapshots.md), [old versions and locked objects](versions.md), [deleting old files](lifecycle.md), and [bucket policies](policies.md).
