# Snapshots

A snapshot keeps the contents of a bucket as they were at one moment. Nobody can change the files in it, not even root.

```bash
sennit snapshot create photos before-cleanup        # add --keep 30d to delete it automatically
sennit snapshot create photos 2026-accounts --keep 1y --lock   # nobody can delete it before then
sennit snapshot list photos
sennit snapshot delete photos before-cleanup
```

- **A snapshot is ready immediately**, however large the bucket is, and shows the whole bucket at a single moment.
- **A new snapshot takes no space of its own.** After that, content that is changed or deleted in the bucket stays on the disks until the snapshot is deleted.
- **Only an admin** can create and delete snapshots, on the command line or in the web UI with full access. With `--lock`, not even an admin can delete a snapshot before its time is over: see [immutable snapshots](immutable-snapshots.md).

## Automatic snapshots

```bash
sennit snapshot schedule photos hourly=2d daily=30d weekly=12w
sennit snapshot schedule photos                     # shows the schedule
sennit snapshot schedule photos none                # removes it, existing snapshots stay until their time is over
```

Each rule sets how often to create a snapshot and how long to keep it: `30m=6h`, `6h=1w`, `daily=30d`. The active master creates the snapshots on the hour or at midnight, by its own clock, and deletes them when their time is over. If several rules are due at the same time, one snapshot is created and kept for the longest of their times. Changes to a rule only apply to new snapshots. `daily=30d,lock` also locks the snapshots for that time.

## Where they are

Snapshots are in the folder `.snapshots` of the bucket, over S3, NFS and a mount:

```bash
ls /mnt/photos/.snapshots
cp /mnt/photos/.snapshots/before-cleanup/2026/trip.jpg /mnt/photos/2026/
```

- **The folder isn't listed**, so that backups and searches don't scan it by accident.
- **To use another name for the folder:** `sennit snapshot schedule photos --folder .history`. The name must begin with a dot.

## Getting something back

- **A file:** copy it, as shown above.
- **A folder**, immediately and without copying its content:

  ```bash
  sennit clone photos:.snapshots/before-cleanup/2026 photos:2026-restored
  ```

- **In the web UI:** open the bucket, then Snapshots, Browse, and Restore beside a file or folder. The restored copy is placed next to the current one, which stays unchanged.

## Good to know

- **The first change in a folder after a snapshot** writes a record for each file in that folder, but not for files in its subfolders. With a few hundred files, nobody notices. In a folder with hundreds of thousands of files, that one change takes seconds, so don't create a snapshot of such a bucket every minute.
- **Databases** can stay open while a snapshot is created. The snapshot has all data that the databases were told was safe at that moment, as after a power cut. They can start from it with their usual recovery.
- **A snapshot is not a backup:** if the cluster is lost, its snapshots are lost too. [Send](send.md) the bucket to another cluster as a backup, and [get it back](send.md#getting-your-data-back) from there if you need to.
- **A bucket with snapshots can't be deleted**, and its size doesn't include them.
- A bucket can have up to 5,000 snapshots and 10 schedule rules.
