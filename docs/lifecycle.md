# Deleting old files automatically

A bucket can have rules that automatically delete files and old versions after a time:

```bash
sennit bucket lifecycle logs --expire 30d                              # all files, after 30 days
sennit bucket lifecycle photos --prefix tmp/ --expire 7d --uploads 3d  # adds a rule for tmp/
sennit bucket lifecycle photos --old-versions 90d --keep 3             # old versions, except the newest 3 of each file
sennit bucket lifecycle photos                                         # shows the rules
sennit bucket lifecycle photos --remove tmp/
```

You can also set the rules in the web UI, in the bucket's settings, and with S3's `PutBucketLifecycleConfiguration` (for S3 admins). All three show the same rules.

| Flag | S3 | What is deleted |
| --- | --- | --- |
| `--expire 30d` | `Expiration` `Days` | Files of that age. In a bucket that keeps [versions](versions.md), they become old versions, under a delete marker |
| `--expire-from 2027-12-31` | `Expiration` `Date` | All files, from that day on |
| `--markers` | `ExpiredObjectDeleteMarker` | Delete markers that have no versions left under them. With `--expire`, these are deleted anyway once they reach that age |
| `--old-versions 90d` | `NoncurrentVersionExpiration` | Versions that were replaced or deleted that long ago |
| `--keep 3` | `NewerNoncurrentVersions` | Used with `--old-versions`: the newest 3 old versions of each file are kept |
| `--uploads 7d` | `AbortIncompleteMultipartUpload` | Multipart uploads that weren't finished |

You can limit a rule to a `--prefix`, to objects with certain S3 tags (`--tag`), and to a size with `--min-size` and `--max-size`. If several rules match, they all apply.

- **A new rule runs for the first time a few seconds after you set it.** Everything that is old enough by then is deleted immediately, so try a rule with a small prefix first. After that, rules run once a day, after midnight UTC.
- **Days** are counted from when an object was uploaded over S3. For a file that was changed on a mount or over NFS, they are counted from its last change, including changes to its name, owner or mode. They end at midnight UTC, as with S3. Reading a file makes no difference. Setting a time with `touch` counts as a change, like any other.
- **Files created on a mount or over NFS** are deleted too. Folders that only existed to hold such files are removed with them. Folders that somebody created stay, and so do symbolic links.
- **Never deleted:** files in [snapshots](snapshots.md), and [locked](versions.md#locked-objects) versions until their time is over.
- **The active master does the deleting,** a hundred files at a time, and handles other requests in between. If it stops, the next active master continues. The time used is the cluster's own, as for locks.
- **There are no storage classes,** so S3's `Transition` is refused. To move old files to other disks, use the bucket's [archive setting](tags-and-archiving.md).
- A bucket can have up to 1,000 rules, and a rule can wait up to 36,500 days.
