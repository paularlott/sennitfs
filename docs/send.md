# Sending to another cluster

`sennit send` makes a folder of another cluster the same as one here. Run it again, from cron for instance, and it sends only what changed since.

```bash
sennit send photos: photos-copy: --to-masters backup1=10.1.0.1:7700 --to-key-file /etc/sennitfs/backup.token --keep 90d
```

- **`FROM` and `TO`** are written `BUCKET:PATH`, and `BUCKET:` is all of a bucket. The bucket in `TO` has to be there.
- **`--to-key-file`** is a key or a [user's token](users.md) of the other cluster that may write to the bucket. With `--keep`, a snapshot is made there when all has arrived and kept that long, for which the token has to control the cluster (`sennit user token NAME --control`).
- **Here** it needs a key for the role `admin`, as a snapshot of the bucket is made to send from. That is kept until the next time, so that only what differs from it has to be looked at.

## What it does

1. It makes a snapshot, and asks the masters what differs from the one that was sent before. Nothing is walked through.
2. It sends new and changed files, as a whole. Of files over 8 MB with few changes, only the changed parts.
3. It renames, deletes and sets owners, modes and times. Then `TO` is as the snapshot is.

**If it is cut off, run it again:** it goes on from what has arrived.

## Good to know

- **This machine has to reach the masters and the chunk servers of both clusters.** Over a line you don't trust use a VPN, though all traffic is encrypted.
- **While it runs `TO` has old and new files.** Use the snapshots that `--keep` makes, which are whole.
- **What others change in `TO` isn't noticed.** `--all` compares everything by size and time.
- **A `TO` that has something else in it is refused**, unless you give `--replace`: what isn't in `FROM` is then deleted.
- **Neither cluster depends on the other.** They can have different versions, copies and chunk sizes only as far as the [versions](servers-and-disks.md) work together.
- The other cluster keeps its snapshots for as long as it is told, also when this one deletes everything. **So give the token of a user there, not the cluster key**, and know that a token with `--control` can delete snapshots too. Without it, have the other cluster make them by [a schedule](snapshots.md) of its own.
