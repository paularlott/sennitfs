# Immutable snapshots

Locked snapshots protect against ransomware, a faulty program, or somebody who deletes too much. Nobody can change the files in a snapshot, not even root on a mount. With a lock, nobody can delete the snapshot before its time is over either.

```bash
sennit snapshot create photos before-upgrade --keep 30d --lock     # one, now
sennit snapshot schedule photos hourly=2d daily=30d,lock           # automatically, each day
sennit snapshot list photos                                        # shows which are locked, and until when
```

In the web UI: open the bucket, **Snapshots**, and tick **Lock it for this time**, or **Locked** in the schedule.

- **Nobody can undo a lock,** not even with the cluster key. Try it with a short time first, like `--keep 1h`.
- **When its time is over, a locked snapshot is deleted automatically,** like any snapshot with a limited time.
- **Changing or removing the schedule** only affects new snapshots. Existing ones stay locked until their time is over.
- **If several rules are due at the same time,** one snapshot is created. It is kept for the longest time of these rules, and locked for the longest time of a rule with `,lock`.
- **Locked snapshots use space:** content that is changed or deleted in the bucket stays on the disks until the last snapshot that contains it is gone. If the disks fill up, only adding disks helps. So start with a few weeks, not years.
- **The bucket can't be deleted** while it has a snapshot.

To [get something back](snapshots.md#getting-something-back), copy the file, or clone a whole folder.

## What a lock can't stop

A lock holds against every command and every client. It doesn't hold against somebody who controls the machines:

- **Root on the machines** can destroy the disks, or the metadata on all masters.
- **Setting the active master's clock forward** ends locks early.

The same is true for [locked objects](versions.md#what-it-cant-stop). A second cluster helps against this.

## Also on a second cluster

Someone who takes over the first cluster, including its cluster key, can't delete the snapshots on the second cluster. This also helps if the first cluster is lost.

1. **On the second cluster**, create a bucket with its own schedule of locked snapshots, and a user who can only write to that bucket. Leave out `--control`:

   ```bash
   sennit bucket create photos-copy
   sennit snapshot schedule photos-copy daily=90d,lock
   sennit user create sender --mount photos-copy
   sennit user token sender --out sender.token
   ```

2. **On the first cluster**, copy `sender.token` to `/etc/sennitfs` and send the bucket each day, for example from cron. Only changes are sent:

   ```bash
   sennit send photos: photos-copy: --to-masters backup1=10.1.0.1:7700 --to-key-file /etc/sennitfs/sender.token
   ```

3. **Check the snapshots** now and then, on the second cluster: `sennit snapshot list photos-copy`.

- **Send well before midnight,** because daily snapshots are created then. A snapshot that is created during a send has part of the old state and part of the new.
- **Leave out `--keep`:** it creates the snapshot from the first cluster, which needs `--control`.
- **Keep the keys apart:** have other people, or at least other passwords, for the second cluster.

The second cluster can also [fetch the files itself](send.md#a-backup-cluster-that-fetches-the-files), so that the first cluster needs no key for it. To restore files, see [getting your data back](send.md#getting-your-data-back).

## For single files

Programs that store backups or records over S3 can have each file locked as it arrives, without a snapshot: `sennit bucket create backups --object-lock "compliance 30d"`. This doesn't lock files that are written through a mount or NFS. See [locked objects](versions.md#locked-objects).
