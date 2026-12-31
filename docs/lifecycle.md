# Deleting what is old

Rules for a bucket, by which files and old versions are deleted when their time has come:

```bash
sennit bucket lifecycle logs --expire 30d                              # all files, 30 days old
sennit bucket lifecycle photos --prefix tmp/ --expire 7d --uploads 3d  # one more rule, for tmp/
sennit bucket lifecycle photos --old-versions 90d --keep 3             # old versions, but for the newest 3 of each
sennit bucket lifecycle photos                                         # shows them
sennit bucket lifecycle photos --remove tmp/
```

They are also in the web UI, under a bucket's settings, and S3's `PutBucketLifecycleConfiguration` (for S3 admins). All show the same rules.

| Flag | S3 | What goes |
| --- | --- | --- |
| `--expire 30d` | `Expiration` `Days` | Files that old. In a bucket that keeps [versions](versions.md) they become old versions, under a delete marker |
| `--expire-from 2027-12-31` | `Expiration` `Date` | All files, from that day on |
| `--markers` | `ExpiredObjectDeleteMarker` | Delete markers that no version is left under. With `--expire` they do anyway, once they are that old |
| `--old-versions 90d` | `NoncurrentVersionExpiration` | Versions that were replaced or deleted that long ago |
| `--keep 3` | `NewerNoncurrentVersions` | But not the newest 3 of each file |
| `--uploads 7d` | `AbortIncompleteMultipartUpload` | Uploads in parts that weren't finished |

A rule can be held to a `--prefix`, to S3's `--tag`s, and to a size with `--min-size` and `--max-size`. If several rules fit, each does its part.

- **The first time is a few seconds after a rule is set.** What is old enough by then goes at once, so try a rule with a small prefix first. From then on it is once a day, after midnight UTC.
- **Days** begin when an object is put over S3. For a file that was changed on a mount or over NFS they begin with its last change, also of its name, owner or mode. They end at midnight UTC, as with S3. Reading makes no difference. Setting a time with `touch` does count, as any other change.
- **Files made on a mount or over NFS** are deleted too. Folders that were only there for such files go with them; those that somebody made stay, and so do symbolic links.
- **Never deleted:** what is in [snapshots](snapshots.md), and what is [locked](versions.md#locked-objects) until its time is over.
- **The active master does it,** a hundred at a time, with others' requests in between. If it stops, the next one goes on. Time is the cluster's own, as for locks.
- **There are no storage classes,** so S3's `Transition` is refused. To move what is old to other disks, use the bucket's [archive setting](tags-and-archiving.md).
- There can be 1,000 rules, and up to 36,500 days.
