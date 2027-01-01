# Buckets

A bucket has files and folders, and rules for them. The same bucket is seen over S3, NFS and a mount.

```bash
sennit bucket create photos --uid 1000 --gid 1000
sennit bucket list
sennit bucket set photos --copies 3
sennit bucket delete photos            # only an empty one
```

**A new bucket's top folder** belongs to root with mode 0755 unless you say otherwise, so ordinary users can't write there over a mount or NFS until you `chown` it.

## Permissions

What S3 and the web UI go by, set when a bucket is made or changed later:

```bash
sennit bucket set team --permissions posix
```

| | `bucket`, unless said otherwise | `posix` |
| --- | --- | --- |
| **Over S3 and in the web UI** | Who may use the bucket may use all files in it, as with other S3 storage | Owner, group and mode of files and folders count too, as on a mount |
| **A new file belongs to** | The owner of the folder it is put in, at the top that of the bucket | The [user](users.md#uid-and-groups) who made it. A folder with setgid gives its group on |
| **Users without a uid** | Like all others | Are refused, but for S3 admins |
| **Mounts and NFS** | Owner, group and mode count | The same |

- **S3 admins** and who may do everything in the web UI aren't checked, like root.
- **A listing leaves out** what is in folders the user can't read. Asking for such a folder is refused.
- **Uploads in parts** are seen only by the user who began them in a bucket with `posix` permissions. With `bucket`, who may use the bucket sees them all, as its files.
- **Changing it** changes no file: each has its owner and mode in both. With `posix`, use `chown` and `chmod` as root on a mount to put right what was made before. With `bucket`, everybody with access to the bucket can open all of it over S3.
- **Between people who mustn't see each other's files, use a bucket for each.** `posix` is for those who share one. It counts for S3 and the web UI. On a mount, root of that machine gets at everything the token may.

## Copies

Each bucket says on how many machines its chunks are kept, and how many of those copies a write waits for:

```bash
sennit bucket create --copies 3 --write-copies 2 media
```

```bash
sennit bucket set media --copies 3 --write-copies 3
```

- **The other copies are made right after,** by the chunk servers from each other. So whoever writes sends 2 copies rather than 3, and can go on writing with one of three machines down. That one gets its copies when it is back.
- **Until then there are only as many as the write waited for.** If all machines with those are lost for good before the others are made, the content is gone. `sennit status` shows how many chunks are waiting.
- **Without `--write-copies` it is 2,** or 1 with a single copy. 1 is allowed, but then one dead disk can take a file that was just saved. As many as `--copies` waits for all.
- Over S3, `CreateBucket` takes the headers `x-sennitfs-copies` and `x-sennitfs-write-copies`. The UI has both as well.
- `late_copies` in `[master]`, 32 by default, is how many are made at once.

## Chunk size

**`--chunk-size`** sets what the files of a new bucket are cut in, from 4KiB to 4MiB, and can't be changed later (over S3 `x-sennitfs-chunk-size`, in bytes). The default, 1 MiB, is right for files. 64KiB is for virtual disks and large databases: small changes here and there then write far less to the disks. Large files are written about half as fast, and there is 16 times as much metadata for them. See [databases and virtual machines](databases.md).

## Quota

How large the files of a bucket may get together:

```bash
sennit bucket set photos --quota 500GB
sennit bucket set photos --quota none
```

- **Each file counts once, with its size,** however many copies there are. A 10 GB file takes 10 GB of the quota, and 20 GB of the disks with 2 copies. The disk figures of `sennit status` and the web UI are of all copies.
- **[Old versions](versions.md) count** as well.
- **Snapshots don't count**, but take room on the disks. Files with holes, and content that is there twice, count in full.
- **When it is full,** S3 answers `QuotaExceeded`, and on a mount and NFS a write fails with "disk quota exceeded". Changes within a file and deleting go on.
- **It can be passed a little.** Several machines that write at the same time each find out about the others within a second or so, and a folder that is cloned as a whole can go over. What was accepted is always kept.
- `df` in the bucket shows the quota as the size of the disk.

See also [tags and archiving](tags-and-archiving.md), to say on which disks, racks or sites the copies are, [snapshots](snapshots.md), [old versions and locked objects](versions.md), [deleting what is old](lifecycle.md), and [bucket policies](policies.md).
