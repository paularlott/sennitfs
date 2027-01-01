# File versions and object lock

## Old versions

A bucket can keep the old versions of files that are replaced or deleted over S3:

```bash
sennit bucket set photos --versioning on
sennit bucket set photos --versioning suspended   # adds no new versions, and keeps the existing ones
sennit bucket delete-versions photos              # deletes all old versions, or those under --prefix 2024/
```

You can also set this in the web UI, in the bucket's settings, and with S3's `PutBucketVersioning` (for S3 admins).

- **Deleting an object puts a delete marker** in its place. To bring the object back, delete the marker by its version id. Deleting a version by its id is permanent.
- **Listings, mounts, NFS, snapshots, clones and `sennit send`** only see the current files. To get old versions, ask for them over S3, by `versionId` or with `ListObjectVersions`. With rclone: `rclone ls --s3-versions`.
- **[Lifecycle rules](lifecycle.md) can delete old versions** after a time: `sennit bucket lifecycle photos --old-versions 90d`.
- **Old versions use space**, and count towards the [quota](buckets.md#quota). `sennit bucket list` shows how many there are. Content that several versions share is stored once, in whole [chunks](buckets.md#chunk-size).
- **A bucket with old versions or delete markers can't be deleted.**
- **Buckets that don't use versioning** have no extra cost.

### What mounts and NFS do

**Old versions are not kept when a file is changed or deleted through a mount or NFS.** A program that writes a file a little at a time would otherwise leave a version for each write. Use [snapshots](snapshots.md) for this: they include all files, whoever wrote them.

| | Over S3, and upload and delete in the web UI | On a mount and over NFS |
| --- | --- | --- |
| A file is replaced | The old version is kept | The old version is gone |
| A file is deleted | It is kept, under a delete marker | It is gone, without a marker. Older versions stay |
| A file is changed in place | Not possible | The current version is changed. Its version id is `null` from then on, because a version id always stands for the same content |
| A file or folder is renamed | Not possible | The current file moves, and older versions stay under the old key |

Folders, links and files with several names have no versions. Keys that end in `/` have none either.

## Locked objects

A locked version can't be changed or deleted until its time is over:

```bash
sennit bucket create records --object-lock on                 # S3 clients choose what to lock, and until when
sennit bucket create records --object-lock "compliance 7y"    # also locks all other uploads for this long
sennit bucket set records --object-lock "governance 30d"      # for new objects, existing ones keep their own lock
```

| | Who can end or shorten the lock early |
| --- | --- |
| **Governance** | An S3 admin who asks for it, with `x-amz-bypass-governance-retention` |
| **Compliance** | Nobody |
| **Legal hold** | Has no time limit: it stays until somebody with write access removes it |

- **A lock applies to every kind of access:** S3, mounts (also for root), NFS, the web UI, the command line, `sennit send` and lifecycle rules. The masters enforce it themselves. On a mount, the error is "operation not permitted".
- **You can still replace the object** or delete it without a version id. The locked version is kept underneath.
- **Object lock turns versioning on**, and neither can be turned off again. `--versioning suspended` is refused.
- **On a mount,** you can't rename a locked file, give it a second name or write to it. In such a bucket, you also can't rename a folder that has something in it. **Files that are created on a mount aren't locked automatically:** the bucket's rule only applies to uploads over S3 or in the web UI.
- **Snapshots** have [a lock of their own](immutable-snapshots.md). Without that lock, a snapshot can be deleted, and the locked versions stay in the bucket.

### What it can't stop

A lock protects against every command and every client, including those with full rights. It doesn't protect against somebody who controls the machines:

- **Anyone who can log in as root on the machines** can delete the chunks from the disks, or the metadata from all masters. If the data is encrypted or signed elsewhere, you would notice this, but it wouldn't be prevented.
- **Anyone who has the cluster key and the masters' disks** can start again from a [copy of the metadata](backup.md) from before a version was locked, or change the metadata with a program of their own.
- **Time** is the cluster's own. It comes from the active master's clock, is written with each change, and never goes back. A client's clock makes no difference, and neither does setting a master's clock back. **Setting a master's clock forward does make a difference:** locks then end early, and the cluster's time stays ahead. So be careful who can log in on the masters.

So for records that you must keep by law, have different people look after the machines and the data, or [send](send.md) the records to a cluster that other people look after.
