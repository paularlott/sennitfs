# Old versions and locked objects

## Old versions

A bucket can keep what S3 replaces and deletes:

```bash
sennit bucket set photos --versioning on
sennit bucket set photos --versioning suspended   # none are added from now on, the old ones stay
sennit bucket delete-versions photos              # all old ones, or those under --prefix 2024/
```

It is also in the web UI, under a bucket's settings, and S3's `PutBucketVersioning` (for S3 admins).

- **Deleting puts a delete marker** in the object's place. Deleting that marker, by its version id, brings the object back. Deleting a version by its id is for good.
- **Listings, mounts, NFS, snapshots, clones and `sennit send`** see only the present files. Old versions are asked for over S3: by `versionId`, or with `ListObjectVersions`. With rclone: `rclone ls --s3-versions`.
- **[Rules](lifecycle.md#deleting-what-is-old) can delete them** when they are old: `sennit bucket lifecycle photos --old-versions 90d`.
- **They take room**, and count for the [quota](buckets.md#quota). `sennit bucket list` shows how many there are. Content that several versions share is stored once, by whole [chunks](buckets.md#chunk-size).
- **A bucket with old versions or delete markers can't be deleted.**
- **Buckets that don't use it** cost what they did.

### What mounts and NFS do

**What a mount or NFS changes or deletes isn't kept.** A program that writes a file a little at a time would leave a version for each write. Use [snapshots](snapshots.md) for that: they have everything, whoever wrote it.

| | Over S3, and upload and delete in the web UI | On a mount and over NFS |
| --- | --- | --- |
| A file is replaced | The old one is kept | It is gone |
| A file is deleted | It is kept, under a delete marker | It is gone, without a marker. Older versions stay |
| A file is changed in place | Can't be done | The change is made in the present version. It is called `null` from then on, as a version id always means the same content |
| A file or folder is renamed | Can't be done | The present file moves, older versions stay under the old key |

Folders, links and files with several names have no versions, and a key that ends in `/` neither.

## Locked objects

A locked version can't be changed or deleted until its time is over:

```bash
sennit bucket create records --object-lock on                 # S3 clients say which, and until when
sennit bucket create records --object-lock "compliance 7y"    # and all others for this long
sennit bucket set records --object-lock "governance 30d"      # for new ones, those there are keep their own
```

| | Who can end it early, or shorten it |
| --- | --- |
| **Governance** | An S3 admin who asks for that, with `x-amz-bypass-governance-retention` |
| **Compliance** | Nobody |
| **Legal hold** | Has no time: it is there until somebody who may write takes it away |

- **It holds for every way in:** S3, mounts and their root, NFS, the web UI, the command line, `sennit send` and lifecycle rules. The masters see to it themselves. On a mount it is "operation not permitted".
- **Putting another object in its place** and deleting without a version id go on working. The locked version is kept below.
- **The bucket keeps versions then**, and neither that nor the locks can be switched off again. `--versioning suspended` is refused.
- **On a mount,** a locked file can't be renamed, get a second name or be written to, and a folder with something in it can't be renamed in such a bucket. **Files made there aren't locked by themselves:** the bucket's rule is for what is put over S3 or in the web UI.
- **Snapshots** have [a lock of their own](immutable-snapshots.md). Without it they can be deleted, and what is locked in the bucket stays there.

### What it can't stop

It protects from every command and every client, also those with all rights. It doesn't from somebody who has the machines:

- **Who can log in as root on the machines** can delete the chunks from the disks, or the metadata from all masters. Bytes that are encrypted or signed elsewhere would show it, but not prevent it.
- **Who has the cluster key and the masters' disks** can start again from a [copy of the metadata](backup.md) from before a version was locked, or change it with a program of their own.
- **Time** is the cluster's own. It comes from the active master's clock, is written with each change, and never goes back. A client's clock makes no difference, and setting a master's clock back doesn't either. **Setting a master's clock forward does:** then locks end early, and the time stays there. Keep that for who may log in on the masters.

So for records that the law says must be kept, let other people look after the machines than after the data, or [send](send.md) them to a cluster that others look after.
