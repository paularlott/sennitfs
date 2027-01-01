# Snapshots

A snapshot keeps what a bucket has at one moment. Nobody can change what is in it, not even root.

```bash
sennit snapshot create photos before-cleanup        # --keep 30d to have it go by itself
sennit snapshot create photos 2026-accounts --keep 1y --lock   # nobody can delete it before
sennit snapshot list photos
sennit snapshot delete photos before-cleanup
```

- **It is there at once**, however large the bucket is, and is one moment of all of it.
- **It takes no room of its own.** It then keeps the content that is changed or deleted in the bucket, until it goes itself.
- **Only an admin** makes and deletes them: on the command line, or in the web UI with full access. With `--lock` not even an admin can delete one before its time: [snapshots that can't be changed or deleted](immutable-snapshots.md).

## Made by themselves

```bash
sennit snapshot schedule photos hourly=2d daily=30d weekly=12w
sennit snapshot schedule photos                     # shows it
sennit snapshot schedule photos none                # ends it, those there are stay until their time
```

Each rule is how often, and how long to keep them: `30m=6h`, `6h=1w`, `daily=30d`. The active master makes them on the hour or at midnight, by its clock, and deletes them when their time is over. If several rules are due at once one is made, and kept for the longest time. A changed rule is for snapshots made from then on. `daily=30d,lock` also locks them for that time.

## Where they are

In the folder `.snapshots` of the bucket, over S3, NFS and a mount:

```bash
ls /mnt/photos/.snapshots
cp /mnt/photos/.snapshots/before-cleanup/2026/trip.jpg /mnt/photos/2026/
```

- **The folder isn't listed**, so that backups and searches don't walk through it by accident.
- **Another name for it:** `sennit snapshot schedule photos --folder .history`. It has to begin with a dot.

## Getting something back

- **A file:** copy it, as above.
- **A folder**, at once and without its content being copied:

  ```bash
  sennit clone photos:.snapshots/before-cleanup/2026 photos:2026-restored
  ```

- **In the web UI:** open the bucket, Snapshots, Browse, and Restore beside a file or folder. It goes beside the present one, which stays as it is.

## Good to know

- **The first change in a folder after a snapshot** writes a record for each file in that folder, not in those below it. With some hundred files nobody notices. In a folder with hundreds of thousands of files that one change takes seconds, so don't take a snapshot each minute of such a bucket.
- **Databases** can be open meanwhile. The snapshot has all that they were told is safe at that moment, as after a power cut, so they start from it with their usual recovery.
- **It is no backup:** it is lost with the cluster. [Send](send.md) the bucket to another one for that.
- **A bucket with snapshots can't be deleted**, and they aren't counted in its size.
- There can be 5,000 for each bucket, and 10 rules.
