# Backup

**Copies aren't a backup**, and neither are [snapshots](snapshots.md): both are lost with the cluster. If you can't afford to lose files, [send](send.md) them to another cluster, or copy them elsewhere with rsync or rclone. `sennit receive` [gets them back](send.md#getting-your-data-back).

## A copy of the metadata, for when all masters are lost

Content is on the chunk servers, but only the masters know which files it belongs to. If the disks of all masters are gone, you need a backup of their metadata to get the files back. Create one from cron, for instance once a day:

```bash
sennit master backup /backup/sennit.copy --keep 7
sennit master backup --chunk-servers     # or on the disks of up to 3 chunk servers, which keep the last 3
```

You can also do both with one command. The file has names, owners, S3 users and where chunks are stored, but no content.

- **It includes everything that was synced before the command started.** The active master first takes in the [journals](journals.md) of files that are being changed, and the command warns if it can't.
- **The file is only written if the backup is complete.** The exit code says if the backup failed.
- **The file isn't encrypted** (S3 secrets are), so keep it where only root can read it.
- **The cluster key isn't in the file**, and you can't use the backup without that key: **keep a copy of the key elsewhere too**.

**Set `unused_time` in `[master]` to more than the time between backups**, such as `"26h"` for a daily one. Content that no file uses any more is deleted after `unused_time`, 10 minutes by default, plus about 10 more minutes. With the default, files that were changed or deleted after the backup come back without their content. The longer time costs disk space: everything that is overwritten or deleted stays for 26 hours, with all its copies. The command warns when the previous backup is older than `unused_time`.

## Starting again from a copy

1. Stop any masters that are left. If one still has its data, [continue with that one](masters.md#continuing-with-one-master) instead.
2. On one machine that will be a master, run `sennit master rescue /backup/sennit.copy --config ...`. To use the newest backup on the chunk servers instead, give `--chunk-servers 10.0.0.1:7700,10.0.0.2:7700`. The command shows how old the backup is and asks for confirmation.
3. Start that master. It is the only one, and the cluster works again. Until there are others, its disk has the only copy of the metadata. So start two more masters with no data and add each of them: `sennit master add NAME=HOST:PORT`.
4. Restart S3 and NFS servers that kept running, and remount all mounts. Otherwise they can keep showing changes from after the backup.
5. Once all chunk servers are back, `sennit repair damaged` lists the files that can't be read.

**If you used the wrong backup and rescue again from another one,** delete `masters.json` in the `data` folder of every chunk, S3 and NFS server, and restart them. That file identifies the first rescued cluster, so they refuse the second one: their log says `a master is of another cluster`, and names the file.

All changes made after the backup are lost. That includes keys: a key created after the backup isn't known, and you must create it again. **A key revoked after the backup is valid again**: check `sennit key list`. An old master that turns up later is refused. Chunks stored after the backup no longer belong to any file. They are kept for 30 days (`rescue_wait` in `[master]`) and counted by `sennit repair damaged`, but nothing puts them back into files.
