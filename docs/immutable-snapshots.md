# How to keep snapshots that can't be changed or deleted

For ransomware, a program that goes wrong, or somebody who deletes too much. There are three levels:

| | Content can be changed | Can be deleted early | What to use |
| --- | --- | --- | --- |
| **1. Snapshots** | By nobody, not even root on a mount | By who manages the cluster | `sennit snapshot schedule` |
| **2. Snapshots on a second cluster** | By nobody | Only by who manages the second cluster | `sennit send`, and a schedule there |
| **3. Locked files** | By nobody | By nobody, until their time is over | `--object-lock` |

**Snapshots themselves can't be locked:** who manages a cluster can delete its snapshots. Use level 2 or 3 if that is a risk.

## 1. Snapshots on the same cluster

```bash
sennit snapshot schedule photos hourly=2d daily=30d weekly=12w
sennit snapshot list photos
```

Enough against what happens on clients: whoever uses the files over a mount, NFS or S3 can neither change nor delete a snapshot, whatever rights they have to the bucket. These can:

- users with full access to the web UI
- users with `--control`, with their token
- who has the cluster key, or a key for the role `admin`

So give these to few people, and give servers that mount a bucket a [token](users.md#production-and-development-apart) without `--control`. [Getting something back](snapshots.md#getting-something-back) is a copy, or a clone for a whole folder.

## 2. Snapshots on a second cluster

Whoever takes over the first cluster, its cluster key included, still can't delete the snapshots on the second. This also helps when the first one is lost.

1. **On the second cluster**, make a bucket that keeps its own snapshots, and a user who may only write to it. Leave out `--control`, as that could delete snapshots:

   ```bash
   sennit bucket create photos-copy
   sennit snapshot schedule photos-copy daily=90d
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

## 3. Files that nobody can delete

For backups and records that programs put there over S3. Each upload is locked for the time you choose:

```bash
sennit bucket create backups --object-lock "compliance 30d"
```

- **`compliance`:** nobody can change or delete a locked file before its time is over, also not who manages the cluster. Try it with a short time first, as there is no way back.
- **`governance`:** the same, but an S3 admin can end it early.
- **Only for uploads over S3 and in the web UI.** Files written through a mount or NFS aren't locked.
- **It can't be switched off** for the bucket, and locked files take their room until their time is over. New times count for new uploads.

[Locked objects](versions.md#locked-objects) has the details, and what even this [can't stop](versions.md#what-it-cant-stop): somebody with root on the machines can destroy the disks. Level 2 helps against that.
