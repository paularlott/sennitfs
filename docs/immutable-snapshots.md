# How to keep snapshots that can't be changed or deleted

For ransomware, a program that goes wrong, or somebody who deletes too much. Nobody can change what is in a snapshot, not even root on a mount. With a lock, nobody can delete it before its time either.

```bash
sennit snapshot create photos before-upgrade --keep 30d --lock     # one, now
sennit snapshot schedule photos hourly=2d daily=30d,lock           # each day, by itself
sennit snapshot list photos                                        # shows which are locked, and until when
```

In the web UI: open the bucket, **Snapshots**, and tick **Lock it for this time**, or **Locked** in the schedule.

- **Nobody can undo it,** not even with the cluster key. Try it with a short time first, like `--keep 1h`.
- **Afterwards it is deleted automatically,** like any snapshot with a limited time.
- **Ending or changing the schedule** counts for new snapshots. Those made stay locked until their time.
- **If several rules are due at once** one snapshot is made. It is kept for the longest time, and locked for the longest time of a rule with `,lock`.
- **It takes room:** what is changed or deleted in the bucket stays on the disks until the last snapshot with it is gone. If the disks fill up, only more disks help. So begin with a few weeks, not years.
- **The bucket can't be deleted** while it has a snapshot.

[Getting something back](snapshots.md#getting-something-back) is a copy, or a clone for a whole folder.

## What a lock can't stop

It holds against every command and every client. It doesn't against somebody who has the machines:

- **Root on the machines** can destroy the disks, or the metadata of all masters.
- **Setting the active master's clock forward** ends locks early.

It is the same for [locked objects](versions.md#what-it-cant-stop). A second cluster helps against that.

## Also on a second cluster

Whoever takes over the first cluster, its cluster key included, can't delete the snapshots on the second. This also helps when the first one is lost.

1. **On the second cluster**, make a bucket that makes its own locked snapshots, and a user who may only write to it. Leave out `--control`:

   ```bash
   sennit bucket create photos-copy
   sennit snapshot schedule photos-copy daily=90d,lock
   sennit user create sender --mount photos-copy
   sennit user token sender                          # writes sender.token
   ```

2. **On the first cluster**, copy `sender.token` there and send each day, for instance from cron. Only what changed is sent:

   ```bash
   sennit send photos: photos-copy: --to-masters backup1=10.1.0.1:7700 --to-key-file /etc/sennitfs/sender.token
   ```

3. **Check it** now and then, on the second cluster: `sennit snapshot list photos-copy`.

- **Send well before midnight,** as daily snapshots are made then. One that is made during a send has part of the old state and part of the new.
- **Leave out `--keep`:** it makes the snapshot from the first cluster, which needs `--control`.
- **Keep the keys apart:** other people, or at least other passwords, for the second cluster.

More about it: [Sending](send.md).

## For single files

Programs that put backups or records there over S3 can have each file locked as it arrives, without a snapshot: `sennit bucket create backups --object-lock "compliance 30d"`. Files written through a mount or NFS aren't locked by that. See [locked objects](versions.md#locked-objects).
