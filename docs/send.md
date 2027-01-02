# Sending to another cluster, and getting data back

`sennit send` makes a folder on another cluster the same as a folder on this one. Run it again, for example from cron, and it only sends what changed since the last time. `sennit receive` does the same in the other direction: see [getting your data back](#getting-your-data-back).

```bash
sennit send photos: photos-copy: --to-masters backup1=10.1.0.1:7700 --to-key-file /etc/sennitfs/backup.token --keep 90d
```

- **`FROM` and `TO`** are written as `BUCKET:PATH`, and `BUCKET:` is the whole bucket. The bucket in `TO` must already exist.
- **`--to-key-file`** is a key or a [user's token](users.md) of the other cluster that can write to the bucket. With `--keep`, a snapshot is created there once everything has arrived, and kept for that long. This needs the token of a user who can manage the other cluster (`sennit user access` or `sennit user create` with `--control`).
- **On this cluster** you need a key for the role `admin`, because the files are sent from a snapshot of the bucket, which the command creates. That snapshot is kept until the next send, so that the next send only has to check what differs from it. To send an existing snapshot instead, add `--snapshot NAME`, or `--snapshot latest` for the newest. A token that can read the bucket is then enough on this cluster.

## What was there before

| `TO` has | What to do | What happens |
| --- | --- | --- |
| Nothing in it | `sennit send photos: photos-copy:` | Everything is sent |
| The result of the last send | Run the same command again | Only what changed since then is checked and sent |
| Other files | Add `--replace` | `TO` becomes the same as `FROM`. Files with the same size and time stay, others are sent, and **files that aren't in `FROM` are deleted** |
| The result of the last send, with another `--chown` | Run it with the new `--chown`, or without | All is compared, and owners are corrected. Content isn't sent again |
| Changes that somebody made there | Add `--all` | `TO` becomes the same as `FROM` again, in the same way |

To add files to a bucket and leave its other files alone, send to a folder in the bucket: `photos-copy:from-home`. Nothing outside that folder is changed.

## What it does

1. It creates a snapshot and asks the masters what differs from the snapshot that was sent before. It doesn't scan any folders.
2. It sends new and changed files as a whole. For files over 8 MB with few changes, it only reads the changed parts.
3. **Only content that the other cluster doesn't have is sent over the network.** The command first asks the other cluster about each chunk, except for chunks up to 64 KB, which are quicker to send than to ask about. So a renamed file, or a bucket that was filled with the same files in another way, needs almost no traffic. This only works if both buckets have the same [chunk size](buckets.md#chunk-size). With different sizes everything still arrives correctly, but the content of each new or changed file is sent, even if it is stored there already.
4. It renames and deletes files, and sets owners, modes and times. After that, `TO` is the same as the snapshot, except for owners set with `--chown`.

**If the command is interrupted, run it again:** it continues from what has already arrived.

## Getting your data back

Run `sennit receive` on the cluster that needs the files. `FROM` is the folder on the other cluster, and `TO` the folder here:

```bash
sennit bucket create photos
sennit receive photos-copy: photos: --from-masters backup1=10.1.0.1:7700 --from-key-file restore.token --snapshot latest
```

For the token, create a user on the other cluster who can only read the bucket:

```bash
sennit user create restore --mount photos-copy:ro
sennit user token restore --out restore.token
```

**To go back to an older state,** for example because damaged files had already been sent, choose a snapshot on the other cluster and name it:

```bash
sennit snapshot list photos-copy                      # on the other cluster
sennit receive photos-copy: photos: --from-config other.toml --snapshot send_2027-01-02_020000.120
```

You can receive one snapshot after another until you find the right one. Only what differs between them is transferred.

- **Snapshots must exist before you need them.** Use `--keep` when you send, or give the bucket on the other cluster [its own schedule](snapshots.md#automatic-snapshots).
- **Without `--snapshot`,** the command creates a snapshot there and receives the current files. This needs the token of a user who can manage the other cluster. If a send was interrupted, the current files can be a mix of old and new, so `--snapshot` is the safer choice.
- **If `TO` still has files in it,** add `--replace`. `TO` then becomes the same as the snapshot: **files that aren't in it are deleted**, and files with the same size and time are left as they are. To keep what is there, receive into a new folder, such as `photos:restored`.
- **If you change files in `TO` after receiving them,** receiving again doesn't undo that. Add `--all` to compare everything.
- **For a single file or folder,** receive only that folder: `photos-copy:2026/trip`.
- **Only files and folders come back.** Create buckets with their settings, and users, yourself. Old [versions](versions.md) of files aren't sent either.
- **Afterwards, send as before.** The first send compares everything, but doesn't send content again that the other cluster has.

`sennit receive` has the same flags as `send`, with `--from-masters`, `--from-key-file` and `--from-config` for the other cluster.

## A backup cluster that fetches the files

You can also run `receive` on the backup cluster each day. The first cluster then has no key for the backup, so nobody can use it to reach the backup. On the first cluster, create a schedule of snapshots and a user who can only read:

```bash
sennit snapshot schedule photos daily=7d
sennit user create backup --mount photos:ro
sennit user token backup --out backup.token
```

On the backup cluster, run this after midnight, when the snapshot exists:

```bash
sennit receive photos: photos-copy: --from-masters node1=10.0.0.1:7700 --from-key-file /etc/sennitfs/backup.token --snapshot latest --keep 90d
```

Keep the snapshots of the first cluster for longer than the time between two runs. Otherwise everything is compared each time, though only changed content is transferred.

## Another owner

Owner and group are kept as numbers. If the other cluster uses others, set them for everything that is sent:

```bash
sennit send site: site: --to-config other.toml --chown 33:33
```

Use `33` for only the owner, or `:33` for only the group. Names such as `www-data:www-data` also work, and are looked up on the machine that runs the command. Use the same `--chown` each time: without it, the next send sets the original owners again.

## Good to know

- **This machine must be able to reach the masters and the chunk servers of both clusters.** Use a VPN over a connection that you don't trust, even though all traffic is encrypted.
- **While a command runs, `TO` has a mix of old and new files.** Use the snapshots that `--keep` creates, which are complete.
- **Changes that others make in `TO` aren't noticed.** Use `--all` to compare everything by size and time.
- **If `TO` has other files in it, the command refuses to run**, unless you use `--replace`. Files that aren't in `FROM` are then deleted.
- **Neither cluster depends on the other.** They can have different numbers of copies and different chunk sizes. Their SennitFS versions can differ too, but only as far as the [versions](servers-and-disks.md) work together.
- The other cluster keeps its snapshots for as long as it was told to, even if this cluster deletes everything. **So use the token of a user on the other cluster, not its cluster key.** A user with `--control` can also delete snapshots. To avoid that, leave out `--control` and have the other cluster create the snapshots with [its own schedule](snapshots.md).
