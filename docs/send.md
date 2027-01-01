# Sending to another cluster

`sennit send` makes a folder on another cluster the same as a folder on this one. Run it again, for example from cron, and it only sends what changed since the last time.

```bash
sennit send photos: photos-copy: --to-masters backup1=10.1.0.1:7700 --to-key-file /etc/sennitfs/backup.token --keep 90d
```

- **`FROM` and `TO`** are written as `BUCKET:PATH`, and `BUCKET:` is the whole bucket. The bucket in `TO` must already exist.
- **`--to-key-file`** is a key or a [user's token](users.md) of the other cluster that can write to the bucket. With `--keep`, a snapshot is created there once everything has arrived, and kept for that long. This needs the token of a user who can manage the other cluster (`sennit user access` or `sennit user create` with `--control`).
- **On this cluster** you need a key for the role `admin`, because the files are sent from a snapshot of the bucket, which the command creates. That snapshot is kept until the next send, so that the next send only has to check what differs from it.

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

## Another owner

Owner and group are kept as numbers. If the other cluster uses others, set them for everything that is sent:

```bash
sennit send site: site: --to-config other.toml --chown 33:33
```

Use `33` for only the owner, or `:33` for only the group. Names such as `www-data:www-data` also work, and are looked up on the machine that runs the command. Use the same `--chown` each time: without it, the next send sets the original owners again.

## Good to know

- **This machine must be able to reach the masters and the chunk servers of both clusters.** Use a VPN over a connection that you don't trust, even though all traffic is encrypted.
- **While the command runs, `TO` has a mix of old and new files.** Use the snapshots that `--keep` creates, which are complete.
- **Changes that others make in `TO` aren't noticed.** Use `--all` to compare everything by size and time.
- **If `TO` has other files in it, the command refuses to run**, unless you use `--replace`. Files that aren't in `FROM` are then deleted.
- **Neither cluster depends on the other.** They can have different numbers of copies and different chunk sizes. Their SennitFS versions can differ too, but only as far as the [versions](servers-and-disks.md) work together.
- The other cluster keeps its snapshots for as long as it was told to, even if this cluster deletes everything. **So use the token of a user on the other cluster, not its cluster key.** A user with `--control` can also delete snapshots. To avoid that, leave out `--control` and have the other cluster create the snapshots with [its own schedule](snapshots.md).
