# Backup

**Copies aren't a backup**, nor are [snapshots](snapshots.md): both are lost with the cluster. For files you can't lose, [send](send.md) them to another cluster, or copy them elsewhere with rsync or rclone.

## A copy of the metadata, for when all masters are lost

Content is on the chunk servers, but which files it belongs to is only on the masters. If the disks of all of them are gone, a copy of their metadata is what brings the files back. Make one from cron, once a day for instance:

```bash
sennit master backup /backup/sennit.copy --keep 7 --config /etc/sennitfs/node1.toml
sennit master backup --chunk-servers --config /etc/sennitfs/node1.toml     # or on up to 3 chunk servers' disks, the last 3 kept
```

Both can be given at once. The file has names, owners, S3 users and where chunks are, and no content. All that was synced before the command began is in it: the active master first takes in the [journals](journals.md) of files that are being changed, and the command warns if it can't. It is there whole or not at all, and the exit code says if it failed. It isn't encrypted (S3 secrets are), so keep it where only root can read. The cluster key isn't in it, and without that key it can't be used: **keep a copy of the key elsewhere too**.

**Set `unused_time` in `[master]` to more than the time between copies**, such as `"26h"` for a daily one. Content that no file uses any more is deleted after `unused_time`, 10 minutes by default, and some 10 minutes more. With the default, files changed or deleted after the copy come back without their content. What it costs is disk space: all that is overwritten or deleted in 26 hours stays that long, with all its copies. The command warns when the copy before is older than `unused_time`.

## Starting again from a copy

1. Stop what is left of the masters. If one still has its data, use that instead: the command says how.
2. On one machine that is to be a master: `sennit master rescue /backup/sennit.copy --config ...`, or `--chunk-servers 10.0.0.1:7700,10.0.0.2:7700` for the newest one there. It shows how old the copy is and asks.
3. Start that master. It is the only one, and the cluster works again. Until there are others its disk has the only copy of the metadata, so start two more with no data and add each: `sennit master add NAME=HOST:PORT`.
4. Restart S3 and NFS servers that went on running, and remount. They can go on showing changes from after the copy.
5. `sennit repair damaged` lists the files that can't be read, once all chunk servers are back.

**Was it the wrong copy, and you rescue again from another?** Then delete `masters.json` in the `data` folder of every chunk, S3 and NFS server, and restart them. They know the first rescued cluster by it, and refuse the second: their log says `a master is of another cluster`, and names the file.

Everything done after the copy is lost. So are keys: one made after it isn't known, and has to be made again. **One revoked after it is good again**: look at `sennit key list`. An old master that turns up later is refused. Chunks stored after the copy are in no file now; they are kept for 30 days (`rescue_wait` in `[master]`) and counted by `sennit repair damaged`, but nothing puts them back into files.
